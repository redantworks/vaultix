# Host filesystem include/exclude patterns

`host_filesystem` policy targets accept `include` and `exclude` glob
lists. Empty `include` means everything; `exclude` wins over `include`.

## Matching rules

- Patterns match the path **relative to the selector root**, not the tar
  entry name. Archive entries are stored as `<base>/<rel>` (for example
  selector `/var/lib/app` stores `app/stats/a.txt`), but the pattern sees
  only `stats/a.txt` — so `stats/*` excludes `<selector>/stats/...`
  without naming the `app/` prefix.
- **Bare base names also match at any depth**: `cache.bin` excludes
  `cache.bin` at the root and in every subdirectory.
- A bare **`*` never crosses `/`**: `stats/*` covers one level of names
  directly under `stats/`. Matching a directory prunes the whole subtree,
  so excluding `stats/*` (or `stats`) still removes deeper files with it.
- A **`**` segment crosses any number of directories**: `data/**` covers
  the whole subtree and `**/*.log` matches at any depth.

## Examples (selector `/var/lib/app`)

| Pattern            | Excludes / includes                          |
| ------------------ | -------------------------------------------- |
| `stats/*`          | `stats/` subtree (one level + pruned below)  |
| `cache.bin`        | Every `cache.bin` at any depth               |
| `*.tmp`            | Every `*.tmp` file at any depth              |
| `data/**`          | The whole `data/` subtree                    |
| `**/*.log`         | Every `.log` file at any depth               |
| `docs/draft.txt`   | Only that one relative path                  |
