# Dexter: Elixir code intelligence

Dexter indexes every module, function, and call site in this Elixir workspace
by parsing source directly (no compilation needed). Use these tools instead of
grep or reading whole files whenever you navigate or ask questions about
Elixir code: they resolve aliases, imports, defdelegate chains, use-chain
injection, and the Elixir stdlib, which text search cannot.

Which tool for which question:

- Locate a symbol by name fragment: `dexter_search`
- Where or what is Module.function: `dexter_definition`
- Understand a module before reading its source: `dexter_module_api`
- Who calls or uses something, and from which function or test: `dexter_references`
  (pass `function` for the calls of a function; without it you get the
  module's aliases, imports, and uses; add `callees: true` to also see what a
  function calls)
- Implementations of a behaviour or protocol: `dexter_implementations`
- What a specific file defines: `dexter_file_outline`
- Dead code: public functions that only tests call, or that nothing calls:
  `dexter_unused` (pass `path` for one directory; confirm each result with
  `dexter_references` before you remove it)
- Project layout and index freshness: `dexter_workspace`
- Rename a module or function everywhere: `dexter_rename_symbol` (writes the
  changes; review with `git diff`)

The index follows file changes and branch switches, so you need not reindex
after edits; `dexter_definition`, `dexter_module_api`, and `dexter_references`
first wait for pending changes when they find nothing. Use
`dexter_reindex` only when `dexter_workspace` says file watching is not
active. An answer that ends with a `Note:` about the index can be incomplete;
retry later.

Several projects: when the session starts in a folder that holds several
repositories (clones and git worktrees), that folder has no index of its own.
Pass `project` to every tool: the directory of the checkout you work in, or
any file in it (absolute, or relative to the session's root). A call without
it answers from the only project with an index, or else lists the projects.
`project` also selects another checkout in any session, for example a worktree
that is nested in the project, and works when the session's root is not a
project.

Elixir specifics: modules are not tied to files (use `dexter_file_outline` for
a file, `dexter_definition` for a module); pass fully-qualified module names,
not aliases; function names take no arity. Functions that a `__using__`
quote block injects resolve through the use chain, but code generated in other
ways (other macros, `unquote` names) can be missing from the index, so an empty
lookup can mean macro-generated code.

Files open with unsaved editor changes are read from the editor buffer; the
answer says so.
