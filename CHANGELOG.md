# Changelog

## Unreleased

### Fixed

- Policy target `include`/`exclude` patterns were not applied to agent
  backups before this fix: the manager never sent them to the agent, so
  every job backed up the whole selector. The patterns are now
  serialized into the poll response and honored by the agent.
- Agent `host_filesystem` include/exclude globs now match against the path
  relative to the selector root instead of the base-prefixed tar entry name,
  so `stats/*` excludes `<selector>/stats/...`. Bare names still match at
  any depth (`cache.bin`), and tar entry names are unchanged
  (`<base>/<rel>`).
- A `**` segment now crosses directories: `data/**` covers the whole
  subtree and `**/*.log` matches at any depth. A bare `*` still never
  crosses `/`, so `stats/*` covers one level of names (the `stats`
  directory itself is pruned, which removes deeper files with it).
- Patterns containing `/` are anchored to the selector root: `stats/*`
  matches `<selector>/stats/...` only, never a nested `sub/stats`.
  Bare names (`cache.bin`, `*.tmp`) still match at any depth.
- Includes with a wildcard before the last segment (`data/*/db/*.sql`,
  `app*/config`) now descend into the directories they need instead of
  pruning them and backing up nothing.
- A plain file pattern no longer prunes whole directories: `config/x`
  excludes one file, and `**/x` excludes files named `x` without
  pruning every directory.
- Including a directory keeps its whole subtree: include `docs` backs
  up everything under `docs/`. Precise file includes
  (`data/*/db/*.sql`) still keep only the matching files.
- Leading/trailing-slash patterns (`/stats`, `stats/`) are rejected at
  policy validation; the agent also trims them defensively so they can
  never silently match nothing.

### Security

- Existing snapshots may contain data that operators believed was
  excluded, possibly including secrets, because include/exclude patterns
  were silently ignored before this fix. Review those snapshots and
  their retention (delete or re-backup anything that should never have
  been stored).

### Upgrade note

- The first backups after the fix will contain less data wherever
  include/exclude patterns are configured, because the patterns now
  take effect. Check your patterns before upgrading so the newly
  applied filters keep everything you need.
- Filtered jobs require an upgraded agent: the manager refuses (fails
  loudly, never dispatches) any job whose pinned targets carry
  include/exclude patterns when the agent predates relative glob
  filtering. Without this gate, an old agent would silently back up the
  wrong set — excludes would match nothing (more data than intended),
  while includes would keep only empty directories (a nearly empty
  snapshot that retention could then keep over good older ones).
  Upgrade agents before relying on filters; unfiltered jobs run
  anywhere as before.
