// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"sort"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/google/ax/client"
	"github.com/google/ax/internal/guest"
	"github.com/google/ax/internal/install/executil"
	"github.com/google/ax/internal/tunnel"
	"github.com/google/ax/internal/version"
	"github.com/google/ax/pkg/apis/v1alpha1"
	"go.yaml.in/yaml/v4"
	"google.golang.org/grpc"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"
)

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(1)
	}

	opts := parseGlobalArgs(os.Args[1:])
	var (
		cmd            = opts.cmd
		cleanArgs      = opts.args
		atespace       = opts.atespace
		explicitServer = opts.server
		kubeContext    = opts.kubeContext
		axNamespace    = opts.namespace
		getOpts        getFlags
		logOpts        logsFlags
	)

	if cmd == "" {
		printUsage()
		os.Exit(1)
	}

	// Commands that don't require an AX server connection
	switch cmd {
	case "version":
		fmt.Printf("ax version %s (API v1alpha1)\n", version.String())
		return
	case "help", "-h", "--help":
		printUsage()
		return
	case "ctx", "context":
		if err := runContext(kubeContext, cleanArgs, os.Stdout); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	case "local":
		if err := runLocal(axNamespace, cleanArgs); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	case "install":
		if err := runInstall(kubeContext, axNamespace, cleanArgs); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	case "uninstall":
		if err := runUninstall(kubeContext, axNamespace, cleanArgs); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	case "tunnel":
		if err := runTunnel(cleanArgs); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
		return
	case "ssh":
		// Answer help and usage errors before resolving the server, which may
		// start a port-forward to the cluster.
		if _, _, help, err := parseSSHArgs(cleanArgs); help || err != nil {
			fmt.Println(sshUsage)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			return
		}
	case "get":
		// As for ssh, answer usage errors before resolving a server.
		var err error
		if getOpts, err = parseGetArgs(cleanArgs); err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n", err)
			os.Exit(1)
		}
	case "logs":
		// As for ssh, answer help and usage errors before resolving a server.
		var err error
		logOpts, err = parseLogsArgs(cleanArgs)
		if logOpts.help {
			fmt.Println(logsUsage)
			return
		}
		if err != nil {
			fmt.Fprintf(os.Stderr, "Error: %v\n%s\n", err, logsUsageLine)
			os.Exit(1)
		}
	case "promote":
		// As for ssh, answer help and usage errors before resolving a server.
		if flags, err := parsePromoteArgs(cleanArgs); flags.help || err != nil {
			fmt.Println(promoteUsage)
			if err != nil {
				fmt.Fprintf(os.Stderr, "Error: %v\n", err)
				os.Exit(1)
			}
			return
		}
	}

	activeTrace = startCommandTrace(cmd, opts.trace, os.Stderr)

	// Resolve the AX server URL (auto-tunneling to active kube context if not explicitly set)
	endResolve := activeTrace.startStep("resolve ax-server address")
	serverURL, err := tunnel.EnsureServerURL(context.Background(), tunnel.Options{
		ServerURL:   explicitServer,
		Context:     kubeContext,
		Namespace:   axNamespace,
		FromEnv:     true,
		FallbackURL: "http://localhost:8080",
		Kubectl:     ensureKubectl,
	})
	endResolve(err)
	if err != nil {
		os.Exit(finish(activeTrace, err, os.Stderr))
	}

	switch cmd {
	case "create":
		var atespaceFlag *string
		if opts.atespaceExplicit {
			atespaceFlag = &atespace
		}
		err = runCreate(serverURL, atespaceFlag, cleanArgs)
	case "get":
		err = runGet(serverURL, atespace, getOpts)
	case "describe":
		err = runDescribe(serverURL, atespace, cleanArgs)
	case "suspend":
		err = runSuspend(serverURL, atespace, cleanArgs)
	case "resume":
		err = runResume(serverURL, atespace, cleanArgs)
	case "promote":
		err = runPromote(serverURL, atespace, cleanArgs)
	case "delete":
		err = runDelete(serverURL, atespace, cleanArgs)
	case "ssh":
		err = runSSH(serverURL, atespace, kubeContext, axNamespace, cleanArgs)
	case "logs":
		err = runLogsCommand(serverURL, atespace, logOpts)
	default:
		activeTrace.end(fmt.Errorf("unknown command %q", cmd))
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", cmd)
		printUsage()
		os.Exit(1)
	}

	if code := finish(activeTrace, err, os.Stderr); code != 0 {
		os.Exit(code)
	}
}

// globalArgs holds the command name, the flags shared by every command, and the
// remaining arguments for the command itself.
type globalArgs struct {
	cmd              string
	args             []string
	atespace         string
	atespaceExplicit bool
	server           string
	kubeContext      string
	namespace        string
	trace            bool
}

// parseGlobalArgs extracts the command name and the global flags from args. It
// stops interpreting flags at "--", so everything after it (for example the
// command run by `ax ssh <task> -- ...`) is passed through to the command intact.
func parseGlobalArgs(args []string) globalArgs {
	defaultNamespace := os.Getenv("AX_SYSTEM_NAMESPACE")
	if defaultNamespace == "" {
		defaultNamespace = v1alpha1.DefaultSystemNamespace
	}
	g := globalArgs{atespace: "default", namespace: defaultNamespace}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			g.args = append(g.args, args[i:]...)
			break
		} else if arg == "-a" || arg == "--atespace" {
			if i+1 < len(args) {
				g.atespace = args[i+1]
				g.atespaceExplicit = true
				i++
			}
		} else if strings.HasPrefix(arg, "--atespace=") {
			g.atespace = strings.TrimPrefix(arg, "--atespace=")
			g.atespaceExplicit = true
		} else if arg == "--server" {
			if i+1 < len(args) {
				g.server = args[i+1]
				i++
			}
		} else if strings.HasPrefix(arg, "--server=") {
			g.server = strings.TrimPrefix(arg, "--server=")
		} else if arg == "--context" {
			if i+1 < len(args) {
				g.kubeContext = args[i+1]
				i++
			}
		} else if strings.HasPrefix(arg, "--context=") {
			g.kubeContext = strings.TrimPrefix(arg, "--context=")
		} else if arg == "-n" || arg == "--namespace" {
			if i+1 < len(args) {
				g.namespace = args[i+1]
				i++
			}
		} else if strings.HasPrefix(arg, "--namespace=") {
			g.namespace = strings.TrimPrefix(arg, "--namespace=")
		} else if arg == "--trace" {
			g.trace = true
		} else if g.cmd == "" && !strings.HasPrefix(arg, "-") {
			g.cmd = arg
		} else {
			g.args = append(g.args, arg)
		}
	}
	return g
}

func printUsage() {
	fmt.Println(`AX CLI - Autonomous agent execution control

Usage:
  ax [command] [flags]

Available Commands:
  create -f <file|url>    Create resources (tasks, workspaces, gateways, models) from one or more files, URLs, or stdin
  get tasks               List tasks
  get task <name>         Get a specific task
  get workspaces          List workspaces
  get workspace <name>    Get a specific workspace
  get gateways            List gateways
  get gateway <name>      Get a specific gateway
  get models              List models
  get model <name>        Get a specific model
                          (get prints a table; -o json or -o yaml prints every field)
  describe task <name>    Show detailed information about a task
  describe workspace <name> Show detailed information about a workspace
  describe gateway <name> Show detailed information about a gateway
  describe model <name>   Show detailed information about a model
  ssh <task-name> [-- cmd] Run a command or shell inside the running task container
                          (Ctrl-C is forwarded; press it twice quickly, or Ctrl-\, to exit locally)
  logs <task-name> -f     Follow the output of a running task (-o json for one JSON object per line)
  suspend task <name>     Suspend execution of a task and checkpoint state
  resume task <name>      Resume execution of a suspended task
  promote task <name> --to <context> Promote a task to another cluster
  delete task <name>      Delete a task
  delete workspace <name> Delete a workspace
  delete gateway <name>   Delete a gateway
  delete model <name>     Delete a model
  local <start|stop|status|delete> Manage local Kubernetes + Substrate + AX environment
  install                 Install or upgrade AX on a Substrate cluster
  uninstall               Uninstall AX from a Substrate cluster
  ctx, context [name]     List or switch active Kubernetes context
  tunnel <list|stop>      Manage background tunnels to Kubernetes clusters
  version                 Print AX version

Flags:
  -a, --atespace string       Task atespace scope (default: "default")
  -n, --namespace string      Kubernetes namespace where AX is installed (default: "ax-system")
  --context string            Kubernetes context (defaults to active kubectx / current-context)
  --server string             AX API server address (default: auto-detected from kube context or $AX_SERVER)
  --trace                     Trace this command and print its trace ID to stderr`)
}

// ensureKubectl finds kubectl for the CLI's port-forwards, downloading the
// pinned release into ~/.ax/bin when none is installed.
func ensureKubectl(ctx context.Context) (string, error) {
	return executil.EnsureKubectl(ctx, executil.OSRunner{}, executil.DefaultToolURLs(), os.Stderr)
}

func getAXClient(serverURL string) (v1alpha1.AXClient, *grpc.ClientConn, error) {
	return client.Dial(context.Background(), client.Options{ServerURL: serverURL}, activeTrace.dialOptions()...)
}

// A nil atespace leaves manifest atespaces unchanged and lets the server default missing ones.
func runCreate(serverURL string, atespace *string, args []string) error {
	manifests, err := manifestsFromArgs(args)
	if err != nil {
		return err
	}
	if len(manifests) == 0 {
		return fmt.Errorf("missing required flag: -f <file|url>")
	}

	client, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	for _, m := range manifests {
		if err := createManifest(client, m.data, atespace); err != nil {
			return fmt.Errorf("%s: %w", m.label, err)
		}
	}
	return nil
}

func createManifest(client v1alpha1.AXClient, data []byte, atespace *string) error {
	// Manifests are parsed here and submitted one resource at a time through the
	// typed RPCs; the server never sees raw YAML.
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	for docIndex := 1; ; docIndex++ {
		var doc yaml.Node
		if err := decoder.Decode(&doc); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return fmt.Errorf("decoding document %d: %w", docIndex, err)
		}
		if doc.Kind == 0 || (doc.Kind == yaml.DocumentNode && len(doc.Content) == 0) {
			continue // empty document, e.g. a trailing "---"
		}
		if doc.Kind == yaml.DocumentNode && len(doc.Content) == 1 {
			root := doc.Content[0]
			// go.yaml.in/yaml/v4 represents empty documents as implicitly tagged null scalars with no value.
			if root.Kind == yaml.ScalarNode && root.Tag == "!!null" && root.Value == "" && root.Style&yaml.TaggedStyle == 0 {
				continue
			}
		}

		kind, name, err := createDocument(context.Background(), client, &doc, atespace)
		if err != nil {
			return fmt.Errorf("creating document %d: %w", docIndex, err)
		}
		fmt.Printf("%s.ax.io/%s created\n", strings.ToLower(kind), name)
	}
}

// createDocument decodes one manifest by its kind and creates the resource with
// the matching RPC. It reports the kind and the name of the resource.
func createDocument(ctx context.Context, client v1alpha1.AXClient, doc *yaml.Node, atespace *string) (kind, name string, err error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var head struct {
		Kind string `yaml:"kind"`
	}
	if err := doc.Decode(&head); err != nil {
		return "", "", fmt.Errorf("reading kind: %w", err)
	}

	switch head.Kind {
	case v1alpha1.KindTask:
		var task v1alpha1.Task
		if err := doc.Decode(&task); err != nil {
			return "", "", err
		}
		if err := setCreateAtespace(task.Metadata, atespace); err != nil {
			return "", "", err
		}
		// CreateTask builds a workspace snapshot when the task's profile differs
		// from its workspace's.
		createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lifecycleRPCTimeout)
		defer cancel()
		res, err := client.CreateTask(createCtx, &v1alpha1.CreateTaskRequest{Task: &task})
		if err != nil {
			return "", "", err
		}
		return head.Kind, res.GetMetadata().GetName(), nil

	case v1alpha1.KindWorkspace:
		var ws v1alpha1.Workspace
		if err := doc.Decode(&ws); err != nil {
			return "", "", err
		}
		if err := setCreateAtespace(ws.Metadata, atespace); err != nil {
			return "", "", err
		}
		// CreateWorkspace returns only once the workspace is pre-warmed.
		createCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lifecycleRPCTimeout)
		defer cancel()
		res, err := client.CreateWorkspace(createCtx, &v1alpha1.CreateWorkspaceRequest{Workspace: &ws})
		return head.Kind, res.GetMetadata().GetName(), err

	case v1alpha1.KindGateway:
		var gw v1alpha1.Gateway
		if err := doc.Decode(&gw); err != nil {
			return "", "", err
		}
		if err := setCreateAtespace(gw.Metadata, atespace); err != nil {
			return "", "", err
		}
		res, err := client.CreateGateway(ctx, &v1alpha1.CreateGatewayRequest{Gateway: &gw})
		return head.Kind, res.GetMetadata().GetName(), err

	case v1alpha1.KindModel:
		var m v1alpha1.Model
		if err := doc.Decode(&m); err != nil {
			return "", "", err
		}
		if err := setCreateAtespace(m.Metadata, atespace); err != nil {
			return "", "", err
		}
		res, err := client.CreateModel(ctx, &v1alpha1.CreateModelRequest{Model: &m})
		return head.Kind, res.GetMetadata().GetName(), err

	case "":
		return "", "", errors.New("missing kind")
	default:
		return "", "", fmt.Errorf("unsupported kind %q (expected Task, Workspace, Gateway, or Model)", head.Kind)
	}
}

// setCreateAtespace fills a missing atespace or rejects a mismatch with an explicit flag.
func setCreateAtespace(meta *v1alpha1.ObjectMeta, atespace *string) error {
	if meta == nil || atespace == nil {
		return nil
	}
	if meta.Atespace != "" && meta.Atespace != *atespace {
		return fmt.Errorf("metadata.atespace %q does not match --atespace %q", meta.Atespace, *atespace)
	}
	meta.Atespace = *atespace
	return nil
}

// listAll returns every resource of a list, following next page tokens until
// the last page.
func listAll[T any](list func(pageToken string) (page []T, nextPageToken string, err error)) ([]T, error) {
	var all []T
	for pageToken := ""; ; {
		page, next, err := list(pageToken)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if next == "" {
			return all, nil
		}
		pageToken = next
	}
}

// getFlags are the arguments of `ax get`.
type getFlags struct {
	args   []string // the resource, then an optional name
	output string   // table, json, or yaml
}

// parseGetArgs reads the arguments of `ax get`.
func parseGetArgs(args []string) (getFlags, error) {
	flags := getFlags{output: "table"}
	for i := 0; i < len(args); i++ {
		arg := args[i]
		key, value, hasValue := strings.Cut(arg, "=")
		switch {
		case key == "-o" || key == "--output":
			if !hasValue {
				i++
				if i == len(args) {
					return flags, fmt.Errorf("%s requires a value", key)
				}
				value = args[i]
			}
			if value != "table" && value != "json" && value != "yaml" {
				return flags, fmt.Errorf("unsupported output format %q (expected: table, json, yaml)", value)
			}
			flags.output = value
		case strings.HasPrefix(arg, "-"):
			return flags, fmt.Errorf("unknown flag %q", arg)
		default:
			flags.args = append(flags.args, arg)
		}
	}
	if len(flags.args) == 0 {
		return flags, errors.New("specify resource to get (e.g. 'ax get tasks' or 'ax get task <name>')")
	}
	return flags, nil
}

// printProto prints msg as JSON or YAML.
func printProto(msg proto.Message, format string) error {
	if format == "yaml" {
		return yaml.NewEncoder(os.Stdout).Encode(msg)
	}
	data, err := protojson.Marshal(msg)
	if err != nil {
		return err
	}
	// protojson's own spacing differs between builds.
	var out bytes.Buffer
	if err := json.Indent(&out, data, "", "  "); err != nil {
		return err
	}
	_, err = fmt.Println(out.String())
	return err
}

func runGet(serverURL, atespace string, flags getFlags) error {
	args := flags.args
	resource := strings.ToLower(args[0])

	client, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	if (resource == "tasks" || resource == "task") && len(args) == 1 {
		tasks, err := listAll(func(pageToken string) ([]*v1alpha1.Task, string, error) {
			resp, err := client.ListTasks(ctx, &v1alpha1.ListTasksRequest{Atespace: atespace, PageToken: pageToken})
			return resp.GetTasks(), resp.GetNextPageToken(), err
		})
		if err != nil {
			return fmt.Errorf("listing tasks: %w", err)
		}
		if flags.output != "table" {
			return printProto(&v1alpha1.ListTasksResponse{Tasks: tasks}, flags.output)
		}
		return printTaskTable(tasks...)
	}

	if (resource == "task" || resource == "tasks") && len(args) >= 2 {
		name := args[1]
		task, err := client.GetTask(ctx, &v1alpha1.GetTaskRequest{Atespace: atespace, Name: name})
		if err != nil {
			return fmt.Errorf("getting task %q: %w", name, err)
		}
		if flags.output != "table" {
			return printProto(task, flags.output)
		}
		return printTaskTable(task)
	}

	if (resource == "workspaces" || resource == "workspace") && len(args) == 1 {
		workspaces, err := listAll(func(pageToken string) ([]*v1alpha1.Workspace, string, error) {
			resp, err := client.ListWorkspaces(ctx, &v1alpha1.ListWorkspacesRequest{Atespace: atespace, PageToken: pageToken})
			return resp.GetWorkspaces(), resp.GetNextPageToken(), err
		})
		if err != nil {
			return fmt.Errorf("listing workspaces: %w", err)
		}
		if flags.output != "table" {
			return printProto(&v1alpha1.ListWorkspacesResponse{Workspaces: workspaces}, flags.output)
		}
		return printWorkspaceTable(workspaces...)
	}

	if (resource == "workspace" || resource == "workspaces") && len(args) >= 2 {
		name := args[1]
		ws, err := client.GetWorkspace(ctx, &v1alpha1.GetWorkspaceRequest{Atespace: atespace, Name: name})
		if err != nil {
			return fmt.Errorf("getting workspace %q: %w", name, err)
		}
		if flags.output != "table" {
			return printProto(ws, flags.output)
		}
		return printWorkspaceTable(ws)
	}

	if (resource == "gateways" || resource == "gateway") && len(args) == 1 {
		gateways, err := listAll(func(pageToken string) ([]*v1alpha1.Gateway, string, error) {
			resp, err := client.ListGateways(ctx, &v1alpha1.ListGatewaysRequest{Atespace: atespace, PageToken: pageToken})
			return resp.GetGateways(), resp.GetNextPageToken(), err
		})
		if err != nil {
			return fmt.Errorf("listing gateways: %w", err)
		}
		if flags.output != "table" {
			return printProto(&v1alpha1.ListGatewaysResponse{Gateways: gateways}, flags.output)
		}
		return printGatewayTable(gateways...)
	}

	if (resource == "gateway" || resource == "gateways") && len(args) >= 2 {
		name := args[1]
		gw, err := client.GetGateway(ctx, &v1alpha1.GetGatewayRequest{Atespace: atespace, Name: name})
		if err != nil {
			return fmt.Errorf("getting gateway %q: %w", name, err)
		}
		if flags.output != "table" {
			return printProto(gw, flags.output)
		}
		return printGatewayTable(gw)
	}

	if (resource == "models" || resource == "model") && len(args) == 1 {
		models, err := listAll(func(pageToken string) ([]*v1alpha1.Model, string, error) {
			resp, err := client.ListModels(ctx, &v1alpha1.ListModelsRequest{Atespace: atespace, PageToken: pageToken})
			return resp.GetModels(), resp.GetNextPageToken(), err
		})
		if err != nil {
			return fmt.Errorf("listing models: %w", err)
		}
		if flags.output != "table" {
			return printProto(&v1alpha1.ListModelsResponse{Models: models}, flags.output)
		}
		return printModelTable(models...)
	}

	if (resource == "model" || resource == "models") && len(args) >= 2 {
		name := args[1]
		m, err := client.GetModel(ctx, &v1alpha1.GetModelRequest{Atespace: atespace, Name: name})
		if err != nil {
			return fmt.Errorf("getting model %q: %w", name, err)
		}
		if flags.output != "table" {
			return printProto(m, flags.output)
		}
		return printModelTable(m)
	}

	return fmt.Errorf("unknown resource %q", resource)
}

var terminalEscaper = strings.NewReplacer("\x1b", "^[", "\r", "\\r")

// escapeWriter shows terminal escape codes as plain text, as kubectl does, so
// that text from a resource or the server cannot control the terminal.
type escapeWriter struct{ w io.Writer }

func (e escapeWriter) Write(p []byte) (int, error) {
	_, err := terminalEscaper.WriteString(e.w, string(p))
	return len(p), err
}

func printTaskTable(tasks ...*v1alpha1.Task) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 8, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tATESPACE\tSTATE\tACTOR\tAGE")
	for _, t := range tasks {
		printTaskRow(w, t)
	}
	return w.Flush()
}

func printWorkspaceTable(workspaces ...*v1alpha1.Workspace) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 8, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tATESPACE\tPHASE\tGIT-REPOS\tMCP-SERVERS")
	for _, ws := range workspaces {
		printWorkspaceRow(w, ws)
	}
	return w.Flush()
}

func printGatewayTable(gateways ...*v1alpha1.Gateway) error {
	w := tabwriter.NewWriter(os.Stdout, 0, 8, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tATESPACE\tEGRESS-RULES")
	for _, gw := range gateways {
		ruleCount := "0"
		if gw.Spec != nil {
			ruleCount = fmt.Sprintf("%d", len(gw.Spec.Egress))
		}
		name := ""
		gwAtespace := ""
		if gw.Metadata != nil {
			name = gw.Metadata.Name
			gwAtespace = gw.Metadata.Atespace
		}
		fmt.Fprintf(w, "%s\t%s\t%s\n",
			name,
			gwAtespace,
			ruleCount,
		)
	}
	return w.Flush()
}

func printModelTable(models ...*v1alpha1.Model) error {
	// The provider and model can be any text.
	w := tabwriter.NewWriter(escapeWriter{os.Stdout}, 0, 8, 3, ' ', 0)
	fmt.Fprintln(w, "NAME\tATESPACE\tPROVIDER\tMODEL")
	for _, m := range models {
		name := ""
		mAtespace := ""
		if m.Metadata != nil {
			name = m.Metadata.Name
			mAtespace = m.Metadata.Atespace
		}
		provider := ""
		modelName := ""
		if m.Spec != nil {
			provider = m.Spec.Provider
			modelName = m.Spec.Model
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n",
			name,
			mAtespace,
			provider,
			modelName,
		)
	}
	return w.Flush()
}

func runDescribe(serverURL, atespace string, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: ax describe <task|workspace|gateway|model> <name>")
	}
	kind := strings.ToLower(args[0])
	name := args[1]

	client, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	out := escapeWriter{os.Stdout}
	if kind == "model" || kind == "models" {
		m, err := client.GetModel(ctx, &v1alpha1.GetModelRequest{Atespace: atespace, Name: name})
		if err != nil {
			return fmt.Errorf("getting model %q: %w", name, err)
		}

		mName := ""
		mAtespace := ""
		if m.Metadata != nil {
			mName = m.Metadata.Name
			mAtespace = m.Metadata.Atespace
		}
		fmt.Fprintf(out, "Name:               %s\n", mName)
		fmt.Fprintf(out, "Atespace:           %s\n", mAtespace)
		if m.Spec != nil {
			fmt.Fprintf(out, "Provider:           %s\n", m.Spec.Provider)
			fmt.Fprintf(out, "Model:              %s\n", m.Spec.Model)
			if params := m.Spec.GetParameters().AsMap(); len(params) > 0 {
				fmt.Fprintln(out, "Parameters:")
				keys := make([]string, 0, len(params))
				for k := range params {
					keys = append(keys, k)
				}
				sort.Strings(keys)
				for _, k := range keys {
					fmt.Fprintf(out, "  %s: %v\n", k, params[k])
				}
			}
			if m.Spec.SecretKey != nil {
				if m.Spec.SecretKey.Name != "" && m.Spec.SecretKey.Key != "" && m.Spec.SecretKey.Name != m.Spec.SecretKey.Key {
					fmt.Fprintf(out, "Secret Key:         %s (key: %s)\n", m.Spec.SecretKey.Name, m.Spec.SecretKey.Key)
				} else if m.Spec.SecretKey.Key != "" {
					fmt.Fprintf(out, "Secret Key:         %s\n", m.Spec.SecretKey.Key)
				} else if m.Spec.SecretKey.Name != "" {
					fmt.Fprintf(out, "Secret Key:         %s\n", m.Spec.SecretKey.Name)
				}
			}
		}
		return nil
	}

	if kind == "gateway" || kind == "gateways" {
		gw, err := client.GetGateway(ctx, &v1alpha1.GetGatewayRequest{Atespace: atespace, Name: name})
		if err != nil {
			return fmt.Errorf("getting gateway %q: %w", name, err)
		}

		gwName := ""
		gwAtespace := ""
		if gw.Metadata != nil {
			gwName = gw.Metadata.Name
			gwAtespace = gw.Metadata.Atespace
		}
		fmt.Fprintf(out, "Name:         %s\n", gwName)
		fmt.Fprintf(out, "Atespace:     %s\n", gwAtespace)
		if gw.Spec != nil {
			if len(gw.Spec.Egress) > 0 {
				fmt.Fprintln(out, "Egress Rules:")
				for _, rule := range gw.Spec.Egress {
					if rule.Http != nil {
						fmt.Fprintf(out, "  - http: %s\n", strings.Join(rule.Http.Hostnames, ", "))
					}
					if rule.Https != nil {
						fmt.Fprintf(out, "  - https: %s\n", strings.Join(rule.Https.Hostnames, ", "))
					}
					if rule.TlsPassthrough != nil {
						fmt.Fprintf(out, "  - tlsPassthrough: %s\n", strings.Join(rule.TlsPassthrough.Hostnames, ", "))
					}
				}
			}
		}
		return nil
	}

	if kind == "workspace" || kind == "workspaces" {
		ws, err := client.GetWorkspace(ctx, &v1alpha1.GetWorkspaceRequest{Atespace: atespace, Name: name})
		if err != nil {
			return fmt.Errorf("getting workspace %q: %w", name, err)
		}
		describeWorkspace(out, ws)
		return nil
	}

	task, err := client.GetTask(ctx, &v1alpha1.GetTaskRequest{Atespace: atespace, Name: name})
	if err != nil {
		return fmt.Errorf("getting task %q: %w", name, err)
	}
	describeTask(out, task)
	return nil
}

// runDelete removes one resource by kind and name.
func runDelete(serverURL, atespace string, args []string) error {
	if len(args) < 2 {
		return fmt.Errorf("usage: ax delete <task|workspace|gateway|model> <name>")
	}
	kind, err := normalizeKind(args[0])
	if err != nil {
		return err
	}

	client, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	timeout := 30 * time.Second
	if kind == v1alpha1.KindTask {
		timeout = 2 * time.Minute
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()

	return deleteResource(ctx, client, kind, atespace, args[1])
}

// deleteResource requests deletion and prints a confirmation.
func deleteResource(ctx context.Context, client v1alpha1.AXClient, kind, atespace, name string) error {
	lower := strings.ToLower(kind)

	var err error
	switch kind {
	case v1alpha1.KindTask:
		_, err = client.DeleteTask(ctx, &v1alpha1.DeleteTaskRequest{Atespace: atespace, Name: name})
	case v1alpha1.KindWorkspace:
		_, err = client.DeleteWorkspace(ctx, &v1alpha1.DeleteWorkspaceRequest{Atespace: atespace, Name: name})
	case v1alpha1.KindGateway:
		_, err = client.DeleteGateway(ctx, &v1alpha1.DeleteGatewayRequest{Atespace: atespace, Name: name})
	case v1alpha1.KindModel:
		_, err = client.DeleteModel(ctx, &v1alpha1.DeleteModelRequest{Atespace: atespace, Name: name})
	default:
		return fmt.Errorf("unsupported kind %q", kind)
	}
	if err != nil {
		return fmt.Errorf("deleting %s %s/%s: %w", lower, atespace, name, err)
	}

	fmt.Printf("%s.ax.io/%s deleted\n", lower, name)
	return nil
}

// normalizeKind maps user-typed kinds ("task", "tasks", "Task") to the canonical
// manifest kind, rejecting anything unknown.
func normalizeKind(kind string) (string, error) {
	switch strings.ToLower(strings.TrimSuffix(kind, "s")) {
	case "task":
		return v1alpha1.KindTask, nil
	case "workspace":
		return v1alpha1.KindWorkspace, nil
	case "gateway":
		return v1alpha1.KindGateway, nil
	case "model":
		return v1alpha1.KindModel, nil
	case "":
		return "", errors.New("missing kind")
	default:
		return "", fmt.Errorf("unsupported kind %q (expected task, workspace, gateway, or model)", kind)
	}
}

const (
	manifestFetchTimeout = 30 * time.Second
	maxManifestBytes     = 4 << 20
)

var manifestHTTPClient = &http.Client{
	Timeout:       manifestFetchTimeout,
	CheckRedirect: checkManifestRedirect,
}

func checkManifestRedirect(req *http.Request, via []*http.Request) error {
	if len(via) >= 10 {
		return errors.New("stopped after 10 redirects")
	}
	if len(via) > 0 && strings.EqualFold(via[len(via)-1].URL.Scheme, "https") && !strings.EqualFold(req.URL.Scheme, "https") {
		return fmt.Errorf("refusing redirect from https to %q", req.URL.Scheme)
	}
	return nil
}

type manifestSource struct {
	label string
	data  []byte
}

// manifestsFromArgs reads every -f/--file manifest in order, including -f= and
// --file= forms, before any resource is created.
func manifestsFromArgs(args []string) ([]manifestSource, error) {
	var manifests []manifestSource
	seenStdin := false
	for i := 0; i < len(args); i++ {
		key, value, hasValue := strings.Cut(args[i], "=")
		if key != "-f" && key != "--file" {
			if args[i] != "-" && strings.HasPrefix(args[i], "-") {
				return nil, fmt.Errorf("unknown flag %q", args[i])
			}
			return nil, fmt.Errorf("unexpected argument %q", args[i])
		}
		if !hasValue && i+1 < len(args) {
			i++
			value = args[i]
		}
		if value == "" {
			return nil, fmt.Errorf("%s requires a file path, URL, or - for stdin", key)
		}
		if value == "-" {
			if seenStdin {
				return nil, errors.New("standard input cannot be used for multiple arguments")
			}
			seenStdin = true
		}
		label := manifestSourceLabel(value)
		data, err := readManifest(value)
		if err != nil {
			return nil, fmt.Errorf("reading %s: %w", label, err)
		}
		manifests = append(manifests, manifestSource{label: label, data: data})
	}
	return manifests, nil
}

func manifestSourceLabel(path string) string {
	if isManifestURL(path) {
		if u, err := url.Parse(path); err == nil {
			return u.Redacted()
		}
	}
	return path
}

func readManifest(path string) ([]byte, error) {
	switch {
	case path == "-":
		return io.ReadAll(os.Stdin)
	case isManifestURL(path):
		return fetchManifest(path)
	default:
		return os.ReadFile(path)
	}
}

func isManifestURL(path string) bool {
	return (len(path) >= 7 && strings.EqualFold(path[:7], "http://")) ||
		(len(path) >= 8 && strings.EqualFold(path[:8], "https://"))
}

func fetchManifest(rawURL string) ([]byte, error) {
	resp, err := manifestHTTPClient.Get(rawURL)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected HTTP status %s", strings.TrimSpace(resp.Status))
	}
	// Read one byte past maxManifestBytes so oversized bodies fail instead of
	// silently truncating mid-stream.
	data, err := io.ReadAll(io.LimitReader(resp.Body, maxManifestBytes+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > maxManifestBytes {
		return nil, fmt.Errorf("manifest exceeds %d bytes", maxManifestBytes)
	}
	return data, nil
}

// lifecycleRPCTimeout bounds suspend/resume RPCs, which wait for Substrate to
// snapshot or restore the task's sandbox. MicroVM-backed sandboxes can take
// well over a minute to snapshot/restore, so this is deliberately generous.
// The server renews its per-task lock lease for as long as the RPC is in
// flight, so this deadline is not constrained by the lock TTL (see
// postgres.Store.Lock).
const lifecycleRPCTimeout = 5 * time.Minute

func runSuspend(serverURL, atespace string, args []string) error {
	name := ""
	if len(args) == 1 {
		name = args[0]
	} else if len(args) >= 2 {
		if args[0] == "task" || args[0] == "tasks" {
			name = args[1]
		} else {
			name = args[0]
		}
	} else {
		return fmt.Errorf("usage: ax suspend task <name>")
	}

	client, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), lifecycleRPCTimeout)
	defer cancel()

	if _, err := client.SuspendTask(ctx, &v1alpha1.SuspendTaskRequest{Atespace: atespace, Name: name}); err != nil {
		return fmt.Errorf("suspending task: %w", err)
	}

	fmt.Printf("task.ax.io/%s suspended\n", name)
	return nil
}

func runResume(serverURL, atespace string, args []string) error {
	name := ""
	if len(args) == 1 {
		name = args[0]
	} else if len(args) >= 2 {
		if args[0] == "task" || args[0] == "tasks" {
			name = args[1]
		} else {
			name = args[0]
		}
	} else {
		return fmt.Errorf("usage: ax resume task <name>")
	}

	client, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), lifecycleRPCTimeout)
	defer cancel()

	if _, err := client.ResumeTask(ctx, &v1alpha1.ResumeTaskRequest{Atespace: atespace, Name: name}); err != nil {
		return fmt.Errorf("resuming task: %w", err)
	}

	fmt.Printf("task.ax.io/%s resumed\n", name)
	return nil
}

func formatAge(d time.Duration) string {
	if d < time.Minute {
		return fmt.Sprintf("%ds", int(d.Seconds()))
	}
	if d < time.Hour {
		return fmt.Sprintf("%dm", int(d.Minutes()))
	}
	if d < 24*time.Hour {
		return fmt.Sprintf("%dh", int(d.Hours()))
	}
	return fmt.Sprintf("%dd", int(d.Hours()/24))
}

func runContext(kubeContext string, args []string, out io.Writer) error {
	if len(args) > 0 && (args[0] == "-h" || args[0] == "--help") {
		fmt.Fprintln(out, "Usage:\n  ax ctx              List Kubernetes contexts and active AX tunnel status\n  ax ctx <name>       Switch active Kubernetes context in kubeconfig")
		return nil
	}
	if len(args) > 1 {
		return fmt.Errorf("too many arguments (usage: ax ctx [context-name])")
	}
	if len(args) == 1 {
		if err := tunnel.SetCurrentContext(args[0]); err != nil {
			return err
		}
		fmt.Fprintf(out, "Switched to context %q.\n", args[0])
		return nil
	}

	entries, err := tunnel.ListContexts(kubeContext)
	if err != nil || len(entries) == 0 {
		ctxName, _ := tunnel.CurrentContext(kubeContext)
		if ctxName == "" {
			fmt.Fprintln(out, "No active Kubernetes context detected.")
			fmt.Fprintln(out, "Fallback server: http://localhost:8080 (or set $AX_SERVER / --server)")
			return nil
		}
		fmt.Fprintf(out, "Active Kubernetes Context: %s\n", ctxName)
		return nil
	}

	// A context has a tunnel for each namespace AX has been reached in.
	tunnels, _ := tunnel.ListTunnels()
	w := tabwriter.NewWriter(out, 0, 8, 2, ' ', 0)
	fmt.Fprintln(w, "CURRENT\tNAME\tCLUSTER\tAX TUNNEL")
	for _, e := range entries {
		cur := ""
		if e.Current {
			cur = "*"
		}
		var tunDescs []string
		for _, t := range tunnels {
			if t.Context != e.Name {
				continue
			}
			status := "Healthy"
			if !tunnel.IsTunnelHealthy(t.Port) {
				status = "Stale"
			}
			tunDescs = append(tunDescs, fmt.Sprintf("127.0.0.1:%d -> %s/%s (%s)", t.Port, t.Namespace, t.Service, status))
		}
		tunDesc := "-"
		if len(tunDescs) > 0 {
			tunDesc = strings.Join(tunDescs, ", ")
		}
		fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", cur, e.Name, e.Cluster, tunDesc)
	}
	return w.Flush()
}

func runTunnel(args []string) error {
	if len(args) == 0 {
		return fmt.Errorf("specify tunnel action: 'ax tunnel list' or 'ax tunnel stop [context]'")
	}

	switch args[0] {
	case "list":
		tunnels, err := tunnel.ListTunnels()
		if err != nil {
			return err
		}
		if len(tunnels) == 0 {
			fmt.Println("No active tunnels found in ~/.ax/tunnels.")
			return nil
		}
		w := tabwriter.NewWriter(os.Stdout, 0, 8, 2, ' ', 0)
		fmt.Fprintln(w, "CONTEXT\tLOCAL PORT\tREMOTE SERVICE\tPID\tSTATUS\tCREATED")
		for _, t := range tunnels {
			status := "Active"
			if !tunnel.IsTunnelHealthy(t.Port) {
				status = "Stale"
			}
			fmt.Fprintf(w, "%s\t%d\t%s/%s\t%d\t%s\t%s\n",
				t.Context, t.Port, t.Namespace, t.Service, t.PID, status, t.CreatedAt.Format("2006-01-02 15:04:05"))
		}
		return w.Flush()

	case "stop":
		if len(args) > 1 {
			ctxName := args[1]
			if err := tunnel.StopTunnelByContext(ctxName); err != nil {
				return fmt.Errorf("stopping tunnel for context %q: %w", ctxName, err)
			}
			fmt.Printf("Tunnel stopped for context %q\n", ctxName)
			return nil
		}
		cur, err := tunnel.CurrentContext("")
		if err != nil || cur == "" {
			return fmt.Errorf("no current context found to stop tunnel")
		}
		if err := tunnel.StopTunnelByContext(cur); err != nil {
			return fmt.Errorf("stopping tunnel for context %q: %w", cur, err)
		}
		fmt.Printf("Tunnel stopped for context %q\n", cur)
		return nil

	default:
		return fmt.Errorf("unknown tunnel subcommand: %s (available: list, stop)", args[0])
	}
}

const sshUsage = `Usage:
  ax ssh <task-name> [-- command...]

Run a command inside a running task's container, or /bin/sh when no command is
given. The task must be Running and have spec.debug: true.

Examples:
  ax ssh task123
  ax ssh task123 -- ls -la /workspace
  ax ssh -a my-atespace task123 -- python3 main.py`

// parseSSHArgs splits the arguments of `ax ssh` into the task name and the command
// to run, defaulting the command to /bin/sh. help reports a -h or --help given in
// place of the task name. Arguments after the task name form the command, passed
// verbatim, with or without a separating "--" directly after the task name.
func parseSSHArgs(args []string) (taskName string, command []string, help bool, err error) {
	if len(args) == 0 || args[0] == "--" {
		return "", nil, false, errors.New("missing task name")
	}
	if args[0] == "-h" || args[0] == "--help" {
		return "", nil, true, nil
	}
	if strings.HasPrefix(args[0], "-") {
		return "", nil, false, fmt.Errorf("unknown flag %q", args[0])
	}

	taskName = args[0]
	// Only a "--" directly after the task name is the separator. Any later "--"
	// belongs to the remote command (for example `git log -- file`).
	rest := args[1:]
	if len(rest) > 0 && rest[0] == "--" {
		rest = rest[1:]
	}
	command = append(command, rest...)
	if len(command) == 0 {
		command = []string{"/bin/sh"}
	}
	return taskName, command, false, nil
}

func runSSH(serverURL, atespace, kubeContext, axNamespace string, args []string) error {
	taskName, cmdToRun, _, err := parseSSHArgs(args)
	if err != nil {
		return err
	}

	client, conn, err := getAXClient(serverURL)
	if err != nil {
		return err
	}
	defer conn.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	task, err := client.GetTask(ctx, &v1alpha1.GetTaskRequest{
		Atespace: atespace,
		Name:     taskName,
	})
	if err != nil {
		return fmt.Errorf("fetching task %q: %w", taskName, err)
	}

	if task == nil || task.Status == nil {
		return fmt.Errorf("task %q has no status available", taskName)
	}

	if task.Status.GetState() != v1alpha1.TaskState_TASK_STATE_RUNNING {
		return fmt.Errorf("task %q is in state %q (must be Running to ssh)", taskName, v1alpha1.FormatTaskState(task))
	}

	if !task.GetSpec().GetDebug() {
		return fmt.Errorf("task %q does not expose guest services; delete the task and create it again with spec.debug: true to enable ax ssh", taskName)
	}

	actor := task.Status.GetActor()
	if actor == "" {
		return fmt.Errorf("task %q has no actor assigned", taskName)
	}

	targetActor := fmt.Sprintf("%s/%s", task.GetMetadata().GetAtespace(), actor)
	guestClient, cleanup, err := dialGuest(targetActor, kubeContext, axNamespace)
	if err != nil {
		return err
	}
	if cleanup != nil {
		defer cleanup()
	}
	defer guestClient.Close()

	// A bare shell on a terminal runs with -i, so it prompts and Ctrl-C stops the
	// command it is running rather than the shell itself.
	if stdinIsTerminal() && len(cmdToRun) == 1 && cmdToRun[0] == "/bin/sh" {
		cmdToRun = []string{"/bin/sh", "-i"}
	}

	// Ctrl-C is passed on to the remote command instead of ending ax ssh. Pressing
	// it twice in quick succession gives up on the session and exits locally, so
	// a hung connection never traps the terminal.
	rawSigs := make(chan os.Signal, 4)
	signal.Notify(rawSigs, os.Interrupt)
	defer signal.Stop(rawSigs)
	sigs := escalateInterrupts(rawSigs, interruptExitWindow, func() {
		fmt.Fprintln(os.Stderr, "\nax ssh: interrupted twice, exiting")
		activeTrace.endWithin(errors.New("ax ssh: interrupted twice"), interruptFlushTimeout)
		os.Exit(130)
	})

	exitCode, err := guestClient.Exec(context.Background(), guest.ExecOptions{
		Command: cmdToRun,
		Stdin:   os.Stdin,
		Stdout:  os.Stdout,
		Stderr:  os.Stderr,
		Signals: sigs,
	})
	if err != nil {
		return err
	}

	if exitCode != 0 {
		return exitCodeError{code: exitCode}
	}

	return nil
}

func dialGuest(targetActor, kubeContext, axNamespace string) (*guest.Client, func(), error) {
	// 1. Connect directly to ATENET_ROUTER_ADDR when set (e.g. in-cluster).
	if routerAddr := os.Getenv("ATENET_ROUTER_ADDR"); routerAddr != "" {
		addr := strings.TrimPrefix(strings.TrimPrefix(routerAddr, "http://"), "https://")
		client, err := guest.Dial(addr, targetActor)
		if err != nil {
			return nil, nil, fmt.Errorf("connecting to guest via atenet-router at %s: %w", addr, err)
		}
		return client, nil, nil
	}

	// 2. Connect via Substrate atenet-router in ate-system (mTLS on 443, falling back to port 80).
	if axNamespace == "" {
		axNamespace = v1alpha1.DefaultSystemNamespace
	}
	client, cleanup, setupErr, dialErr := dialRouterTLS(targetActor, kubeContext, axNamespace)
	if dialErr != nil {
		return nil, nil, dialErr
	}
	if client != nil {
		return client, cleanup, nil
	}

	localPort, cleanup, err := tunnel.PortForward(context.Background(), ensureKubectl, kubeContext, "ate-system", "svc/atenet-router", 80)
	if err != nil {
		return nil, nil, fmt.Errorf("establishing port-forward to atenet-router: %w (%v)", err, setupErr)
	}
	routerEndpoint := fmt.Sprintf("127.0.0.1:%d", localPort)
	client, err = guest.Dial(routerEndpoint, targetActor)
	if err != nil {
		cleanup()
		return nil, nil, fmt.Errorf("connecting to guest via atenet-router at %s: %w", routerEndpoint, err)
	}
	return client, cleanup, nil
}

func dialRouterTLS(targetActor, kubeContext, axNamespace string) (client *guest.Client, cleanup func(), setupErr, dialErr error) {
	tlsCfg, err := tunnel.RouterTLSConfig(context.Background(), ensureKubectl, kubeContext, axNamespace, "ax-server")
	if err != nil {
		return nil, nil, fmt.Errorf("mTLS setup error: %w", err), nil
	}
	localPort, cleanup, err := tunnel.PortForward(context.Background(), ensureKubectl, kubeContext, "ate-system", "svc/atenet-router", 443)
	if err != nil {
		return nil, nil, fmt.Errorf("port 443 forward error: %w", err), nil
	}
	routerEndpoint := fmt.Sprintf("127.0.0.1:%d", localPort)
	client, err = guest.DialTLS(routerEndpoint, targetActor, tlsCfg)
	if err != nil {
		cleanup()
		return nil, nil, nil, fmt.Errorf("connecting to guest via atenet-router at %s: %w", routerEndpoint, err)
	}
	return client, cleanup, nil, nil
}

// interruptExitWindow is how soon a second Ctrl-C must follow the first to end
// ax ssh locally instead of being forwarded to the remote command.
const interruptExitWindow = time.Second

// escalateInterrupts relays each signal from in to the returned channel, except
// that a signal arriving within window of the previous one calls exit instead.
// This keeps a single Ctrl-C going to the remote command while a repeated one
// still works as an escape hatch.
func escalateInterrupts(in <-chan os.Signal, window time.Duration, exit func()) <-chan os.Signal {
	out := make(chan os.Signal, 1)
	go func() {
		var last time.Time
		for sig := range in {
			now := time.Now()
			if !last.IsZero() && now.Sub(last) < window {
				exit()
				return
			}
			last = now
			select {
			case out <- sig:
			default:
			}
		}
	}()
	return out
}

// stdinIsTerminal reports whether standard input is a terminal rather than a
// pipe or file.
func stdinIsTerminal() bool {
	fi, err := os.Stdin.Stat()
	return err == nil && fi.Mode()&os.ModeCharDevice != 0
}
