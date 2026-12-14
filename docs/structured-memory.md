# Structured Memory: Features & Tasks

Beyond freeform notes rooted at `MEMORY.md`, a memd directory can enable
**features** — file-first *kinds of structured memory* the agent keeps for you,
each living in its own folder with its own doctrine and (for built-ins) a rich
dashboard. **Tasks** is the first built-in. **Calendar** is registered but
coming soon.

The guiding idea: a feature is **portable, user-owned, structured memory**, not a
SaaS integration. A `tasks/` folder of Markdown checklists is the agent
*remembering* what you need to do — as plain files you own, identical across every
MCP client — not a to-do SaaS you log into.

## The model: a feature is a self-describing folder

A feature is just another folder in a directory's root (e.g. `tasks/`), marked by
a `_feature.md` doctrine file:

```
<directory>/
  MEMORY.md            # the default "memory" feature
  memory/              # detail files
  tasks/               # the "tasks" feature
    _feature.md        # your preferences (layered on top of the built-in rules)
    inbox.md           # loose tasks
    home-renovation.md # a named list
    paint-bedroom.md   # a task that outgrew its line → its own file
```

- **Enablement is DB-backed and toggled in the UI**, independent of folder
  presence. Disabling a feature keeps the folder and its files — **disable is not
  delete** — it just stops surfacing the feature to agents and hides its
  dashboard. The DB is the source of truth for "is this on"; the folder is the
  source of truth for the data.
- **Enabling scaffolds `tasks/_feature.md`** as a short *preferences template*
  (not a copy of the built-in rules). For git directories the new folder is
  pushed to the directory branch and propagated to connector branches right away.
- **Doctrine is two layers for built-ins:** a stable **base doctrine shipped in
  the server** (how the feature works, the grammar) plus the per-folder
  `_feature.md` **preference overlay** you (or the agent, self-improving) edit —
  e.g. *"always schedule tasks an hour earlier than the real deadline,"* *"tag
  anything work-related with #work."* The `memory_feature_guide` tool composes
  base + overlay on demand; `memory_load` carries only a one-line trigger.

### Two tiers

| | **Built-in features** (tasks, calendar) | **User-created features** (later) |
|---|---|---|
| Doctrine | shipped in the server + a `_feature.md` overlay | a prose `_feature.md` is the whole doctrine |
| Parsing | memd hardcodes the grammar | none |
| Dashboard | rich custom UI (task table, checkboxes, chips) | plain file browser |

Because only the built-ins are parsed (in code, not from the editable file), an
agent refining the prose doctrine can never break the dashboard.

## What the agent sees

Features reach the agent through **progressive disclosure** — a one-line
trigger always in context, the full rules on demand (the same pattern as
Claude Skills and Cursor's agent-requested rules):

- **`memory_load` carries the trigger, not the doctrine.** Its *Structured
  memory* section is one bullet per enabled kind — what it holds and where it
  is on — plus a pointer to call `memory_feature_guide` before creating or
  editing that kind of memory. Each directory's section still shows the live
  derived state; for tasks that's `N open · N done · N overdue · N due soon`
  plus the overdue / due-soon lines, recomputed from the files on every load
  using the same grammar/board the dashboard uses (no second parser, no
  agent-maintained index to trust). Scan reads never bump managed stats or
  trigger a git commit.
- **`memory_feature_guide(feature, directory_id?)` is the on-demand body:**
  the base doctrine, then per directory the user's `_feature.md` preferences
  layered on top and the live state. An agent that never touches tasks never
  pays for the tasks grammar.
- **Preferences are appended quietly.** The `_feature.md` overlay is rendered
  without its managed front matter, and an untouched scaffold (whose guidance
  lives in an HTML comment) renders nothing at all — only rules the user (or
  agent) actually wrote reach context, under a hedged label ("apply where
  relevant; the current request wins").

## Tasks

### The grammar (small, todo.txt-flavored)

```markdown
- [ ] Paint the bedroom  due:2026-06-20 prio:high #home
    - [ ] buy paint
    - [ ] tape edges
    note: Asha wants matte, not gloss
```

- A task is a Markdown checklist line: `- [ ]` (open) / `- [x]` (done).
- Trailing tokens are structured fields: `due:YYYY-MM-DD`, `prio:high|med|low`,
  `#tag`.
- Indented `- [ ]` lines are subtasks.
- Any other indented line (e.g. `note:`) is free text — preserved verbatim, never
  dropped. This escape hatch keeps the format human.

Loose tasks live in `tasks/inbox.md`; group related tasks into named list files
(`tasks/home-renovation.md`). **Filenames are stable nouns** — they never encode
status, priority, or due date, so they don't churn as a task changes.

### Lifecycle: a task graduates

> Born as a **line** in a list → gains **indented detail** in place → **promoted
> to its own file** only when it outgrows the list, leaving the line as a link:
> `- [ ] [Paint the bedroom](paint-bedroom.md)`.

Promoted task files use YAML front matter (`status`, `due`, `prio`) — which lives
in the same managed front-matter block as memd's stats — with the notes in the
body.

### The board

Orientation comes from a derived **board**, not from filenames: open work grouped
by deadline (Overdue / Due this week / Later / No date) with per-list open/total
counts. The files are the single source of truth; the board is recomputed from
them on every read, never trusted blindly.

### Three writers, one file — the edit rule

The same file is read and written by the **agent**, the **human** (in a text
editor), and the **dashboard**. The rule that keeps them from clobbering each
other: **code edits by surgical line operations, never blind re-serialization.**
Checking a box in the UI rewrites *just that line* (`[ ]` → `[x]`); it does not
parse the whole file to structs and write it back, so notes, formatting, and
order survive. Parse-to-model is for display only. Each UI edit also carries the
exact line it last saw, so a stale page can never toggle the wrong task.

## The Tasks dashboard (web UI)

A top-level **Tasks** view (in the sidebar and mobile quick-switcher) shows every
tasks-enabled directory you can see in one table:

- **One row per task**, with its directory and list, sorted by due date (overdue
  and soonest first, undated last). Subtasks sit under their parent; rows carry
  checkboxes, due / priority / tag chips, and any notes. Checking a box does the
  surgical line edit and reloads the table.
- **Add a task** from the row above the table: pick the directory and name the
  list. An empty list means `inbox`; a new name starts a new list file.
- **Hide completed** drops done tasks/subtasks from the table (display-only; the
  files keep them).
- A **directory filter** narrows the view to one directory; a directory card's
  **Tasks** button jumps straight here pre-filtered to it.
- **URL-persisted:** the view and filter live in the hash (`#/tasks` /
  `#/tasks?dir=<directory-id>`), so reload and shareable deep-links work. Every
  other main view is a hash route too (`#/connectors`, …).

Write access follows the same rules as the rest of the directory: the owner and
write-role team members can edit; viewers see a read-only table.

## Super-admin doctrine editor

A super admin can live-edit the global doctrine and each feature's base doctrine
in `/admin` → **Doctrines**. Edits apply **in memory only** — they affect what
connected agents receive immediately but are not persisted, so a restart reverts
to the compiled defaults. This is for tuning wording against real agents, not for
durable configuration.

## Roadmap for features

- [x] Feature framework (DB-backed enablement, folder scaffold, doctrine overlay)
- [x] Tasks: grammar parser, derived board, surfaced in `memory_load`
- [x] Tasks dashboard: cross-directory board/lists, surgical edits, hide-completed,
      URL persistence
- [ ] Promoted-task files surfaced in the board alongside list lines
- [ ] Optional thin `tasks_*` tools (only if agents prove sloppy editing markdown)
- [ ] Calendar feature (its own design for recurrence / timezones / all-day)
- [ ] User-created features surfaced in the file browser
- [ ] Optional one-way external mirror/export (Google / Zoho) — never a dependency

See [`plans/2026-06-14-feature-folders-design.md`](plans/2026-06-14-feature-folders-design.md)
for the design decisions and
[`plans/2026-06-14-feature-folders-progress.md`](plans/2026-06-14-feature-folders-progress.md)
for build status.
