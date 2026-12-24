# The superschematic agent skills

The skills a coding agent reads to build software **with** superschematic:
it declares types, tables, routes, permissions, row access, jobs,
queues, behaviors and stacks in schema files, and lets the compiler
generate the SQL, migrations, validation, servers, OpenAPI, SDKs and
deploys it would otherwise write by hand (D76). `superschematic` is the
skill for the schemas; three shorter ones cover the code beside them. For
search, notifications, outside parties and agent runs, which the generated
servers wire themselves, it names the declarations and the guide that covers each.

```text
.claude-plugin/marketplace.json            the marketplace, at the repository root: one plugin, superschematic
agent/
  .claude-plugin/plugin.json               the plugin
  skills/superschematic/
    SKILL.md                               lean core skill: goal, service kinds, verification loop, boundaries, index
    references/                            on-demand topic guides loaded only when working in that area
      modeling-and-validation.md
      data-and-storage.md
      auth-tenancy-and-compliance.md
      api-realtime-and-mcp.md
      behaviors.md
      orchestration-and-engines.md
      deploy-and-stacks.md
      tasks.md
  skills/superschematic-implement/SKILL.md handlers, jobs and workers: the generated repositories and runtime helpers
  skills/superschematic-frontend/SKILL.md  pages: the generated SDK, live hooks and forms, and the workspace
  skills/superschematic-audit/SKILL.md     the checklist before a pull request
```

Each `SKILL.md` follows the [Agent Skills](https://agentskills.io/specification)
format, so any agent that reads skills can use it. They live outside
`.claude/`, so an agent working on superschematic itself does not load them.

## Install

In Claude Code:

```text
/plugin marketplace add parable-work/superschematic
/plugin install superschematic@superschematic
```

For another agent, or without the marketplace, copy
the directories under `agent/skills/` into the agent's skills directory:
`.claude/skills/` in a project, or `~/.claude/skills/` for every project. A new project can point at them instead of copying:
`superschematic init --agents` writes an `AGENTS.md` and a Claude Code
skill that name the skills of the checkout the project builds against.

The skills need a `superschematic` binary on the `PATH` that has the
`catalog`, `check` and `audit code` commands.

## Why the skill holds no reference tables

Everything the compiler can say about itself, it prints:

```sh
superschematic catalog capabilities   # need -> declaration -> what is generated -> what you write
superschematic catalog scalars        # every scalar, its checks, its SQL and language types
superschematic catalog decorators     # every decorator and wrapper, with its TypeScript declaration
superschematic catalog behaviors      # every behavior @behavior composes, its config, what it adds
superschematic catalog runtime --language go   # what a handler calls, in each server language
```

Each is written from the binary's own registry, the extensions it links
included, so it always matches the compiler the agent builds with. A copy
kept in the skill would drift, and would not know a project's extensions.
`SKILL.md` keeps only what no command prints: what to declare instead of
write, the order of work, the rules that cost a round-trip, and when to
stop and ask the user.

## Changing the skill

- Don't restate a scalar, decorator, flag or default the binary prints.
  Point at the command instead.
- A change to a command the skill names (`init`, `new service`, `check`,
  `build`, `build-all`, `catalog`, `queries verify`, `stack`, `migrate
  plan`, `tasks`, `audit`) updates `SKILL.md`, or the reference file
  that names it, in the same pull request.
- Keep `SKILL.md` short (~150–200 lines): it loads whenever the skill
  triggers. Put feature-specific rules and gotchas into the matching
  `references/*.md` file so agents load only the topic they need.
- Each `name` must match its directory. A new skill joins the list in
  `cli/init_agents.go`, which `init --agents` writes from. Keep
  `description` under 1024 characters: it decides when the skill
  triggers.
- Bump `version` in `agent/.claude-plugin/plugin.json` and the
  marketplace entry together.
- Check a change by giving an agent a task, such as "add a paginated,
  searchable product list with a permission", with and without the change,
  and comparing how much code it writes by hand.
