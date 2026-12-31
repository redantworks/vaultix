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
- Agents that have not been upgraded still match globs against the
  base-prefixed archive name, so relative patterns such as `stats/*` and
  any `**` pattern only take full effect once the agent is upgraded.
  Until then, an old agent may back up more than the patterns intend.
  Upgrade agents before relying on relative or `**` patterns.
