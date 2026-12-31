# Host filesystem include/exclude patterns

`host_filesystem` policy targets accept `include` and `exclude` glob
lists. Empty `include` means everything; `exclude` wins over `include`.

## Matching rules

- Patterns match the path **relative to the selector root**, not the tar
  entry name. Archive entries are stored as `<base>/<rel>` (for example
  selector `/var/lib/app` stores `app/stats/a.txt`), but the pattern sees
  only `stats/a.txt` — so `stats/*` excludes `<selector>/stats/...`
  without naming the `app/` prefix.
- Patterns containing **`/` are anchored** to the selector root: `stats/*`
  matches `<root>/stats/...` only, never `<root>/sub/stats`. Use
  `**/stats/*` to match a name at any depth.
- **Bare base names match at any depth**: `cache.bin` excludes
  `cache.bin` at the root and in every subdirectory, and `*.tmp` matches
  every `*.tmp` file.
- A bare **`*` never crosses `/`**: `stats/*` names the direct children
  of `stats/`. Wildcards may appear in any segment: `data/*/db/*.sql`
  matches `.sql` files under every `data/<name>/db/`.
- Excluding a directory prunes its **whole subtree**, so excluding
  `stats/*` (or `stats`) still removes deeper files with it. A plain file
  pattern never prunes a directory: `config/x` excludes one file, and
  `**/x` excludes files named `x` while keeping everything else.
- A **`**` segment crosses any number of directories**: `data/**` covers
  the whole subtree and `**/*.log` matches at any depth.
- **Including a directory keeps its whole subtree**: include `docs`
  keeps everything under `docs/`, and `docs/*` keeps the direct
  children plus everything below them. A precise file include still
  stays precise: `data/*/db/*.sql` keeps only the matching files.
- Patterns must be **relative**: leading or trailing slashes (`/stats`,
  `stats/`) are rejected. Write `stats`, not `stats/`.

Filtered jobs require an agent with relative-match support; the manager
refuses (fails loudly, never dispatches) a filtered job for an older
agent until it is upgraded. Unfiltered jobs are unaffected.

## Examples (selector `/var/lib/app`)

| Pattern               | Excludes / includes                          |
| --------------------- | -------------------------------------------- |
| `stats/*`             | `stats/` subtree (one level + pruned below)  |
| `**/stats/*`          | Every `stats/` subtree, at any depth         |
| `cache.bin`           | Every `cache.bin` at any depth               |
| `*.tmp`               | Every `*.tmp` file at any depth              |
| `data/**`             | The whole `data/` subtree                    |
| `**/*.log`            | Every `.log` file at any depth               |
| `docs/draft.txt`      | Only that one relative path                  |
| `config/x`            | Only `config/x`; siblings are kept           |
| `docs` (include)      | The whole `docs/` subtree                    |
| `data/*/db/*.sql` (include) | Only the matching `.sql` files         |
