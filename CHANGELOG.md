# Changelog

## Unreleased

### Fixed

- Agent `host_filesystem` include/exclude globs now match against the path
  relative to the selector root instead of the base-prefixed tar entry name,
  so `stats/*` excludes `<selector>/stats/...`. Bare names still match at
  any depth (`cache.bin`), and tar entry names are unchanged
  (`<base>/<rel>`).
- A `**` segment now crosses directories: `data/**` covers the whole
  subtree and `**/*.log` matches at any depth. A bare `*` still never
  crosses `/`, so `stats/*` covers one level of names (the `stats`
  directory itself is pruned, which removes deeper files with it).

### Upgrade note

- Agents that have not been upgraded still match globs against the
  base-prefixed archive name, so relative patterns such as `stats/*` and
  any `**` pattern only take full effect once the agent is upgraded.
  Until then, an old agent may back up more than the patterns intend.
  Upgrade agents before relying on relative or `**` patterns.
