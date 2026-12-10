# AX: preview deck

A 30-slide deck that walks through the whole AX project: why it exists, its architecture, the data model (`Agent*`, `Task`, `Workspace`, `Gateway`, `Model`, `Budget`), the runtime, and the roadmap.

Open `index.html` in a browser. It is self-contained and has no build step.

- `←` / `→`, Space, or click to move between slides; `F` toggles fullscreen.
- `index.html#5` opens slide 5.
- Print to PDF (Cmd+P, no margins) to get one slide per page.

| Slides | Section |
|---|---|
| 1–3 | Title, why AX, what AX is |
| 4–8 | Part 1, Architecture: control plane, PostgreSQL, Agent Substrate, components |
| 9–18 | Part 2, Data model: Agent\*, Task, Workspace, Gateway, Model, Budget, putting it together |
| 19–26 | Part 3, Runtime: lifecycle, warm starts, inside the sandbox, security, custom runners, observability, developer experience |
| 27–30 | Part 4, Roadmap: status of the kinds, what's next, try it |

`Agent*` and `Budget` are proposed kinds and are marked as such in the deck.

Sources: `README.md`, `DESIGN.md`, `docs/*.md`, `pkg/apis/v1alpha1/*.proto`.
