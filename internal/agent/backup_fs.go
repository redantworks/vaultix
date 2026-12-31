package agent

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
)

// Symlink policies for filesystem backup.
const (
	SymlinkPreserve = "preserve" // store the link itself (default)
	SymlinkFollow   = "follow"   // archive the target's content
	SymlinkSkip     = "skip"     // ignore symlinks
)

// FilesystemOptions configures a host_filesystem target backup.
//
// Include/Exclude are glob patterns matched against the path relative to
// the selector root. Patterns containing "/" are anchored to the root
// ("stats/*" is "<root>/stats" only); bare names match the base name at
// any depth ("cache.bin"). A bare "*" never crosses "/"; a "**" segment
// crosses any number of directories ("data/**" is the whole subtree,
// "**/*.log" matches at any depth). Empty include means everything;
// exclude wins over include. Including a directory keeps its whole
// subtree.
type FilesystemOptions struct {
	Include []string
	Exclude []string
	Symlink string // preserve (default) | follow | skip
}

// ParseFilesystemOptions decodes target options. Unknown keys are ignored;
// unknown symlink values are rejected. Patterns are normalized (see
// normalizeGlobs) so a trailing slash can never silently match nothing.
func ParseFilesystemOptions(opts map[string]any) (FilesystemOptions, error) {
	var out FilesystemOptions
	var err error
	if out.Include, err = stringList(opts, "include"); err != nil {
		return out, err
	}
	if out.Exclude, err = stringList(opts, "exclude"); err != nil {
		return out, err
	}
	out.Include = normalizeGlobs(out.Include)
	out.Exclude = normalizeGlobs(out.Exclude)
	out.Symlink = SymlinkPreserve
	if raw, ok := opts["symlink"]; ok {
		s, ok := raw.(string)
		if !ok {
			return out, fmt.Errorf("agent: fs option symlink must be a string")
		}
		switch strings.ToLower(strings.TrimSpace(s)) {
		case SymlinkPreserve, SymlinkFollow, SymlinkSkip:
			out.Symlink = strings.ToLower(strings.TrimSpace(s))
		default:
			return out, fmt.Errorf("agent: fs option symlink must be preserve|follow|skip, got %q", s)
		}
	}
	return out, nil
}

func stringList(opts map[string]any, key string) ([]string, error) {
	raw, ok := opts[key]
	if !ok || raw == nil {
		return nil, nil
	}
	arr, ok := raw.([]any)
	if !ok {
		return nil, fmt.Errorf("agent: fs option %s must be a list of strings", key)
	}
	out := make([]string, 0, len(arr))
	for i, v := range arr {
		s, ok := v.(string)
		if !ok {
			return nil, fmt.Errorf("agent: fs option %s[%d] must be a string", key, i)
		}
		out = append(out, s)
	}
	return out, nil
}

// normalizeGlobs trims whitespace and slashes from each pattern and drops
// empties. Policy validation already rejects leading/trailing slashes, so
// this is defense in depth for older pinned versions and direct callers:
// "stats/" excludes the stats subtree instead of silently matching
// nothing. Blanks are dropped rather than kept as match-nothing patterns,
// so a stray blank can never narrow a backup down to an empty success.
func normalizeGlobs(pats []string) []string {
	if len(pats) == 0 {
		return pats
	}
	out := make([]string, 0, len(pats))
	for _, p := range pats {
		if n := strings.Trim(strings.TrimSpace(p), "/"); n != "" {
			out = append(out, n)
		}
	}
	return out
}

// fsStats accumulates backup counters.
type fsStats struct {
	bytesRead int64
	files     int64
}

// BackupFilesystem streams root (file or directory) as tar+zstd to w,
// honoring include/exclude globs and the symlink policy. Only paths under
// root are read — never anything else. Returns bytes read (pre-compression).
func BackupFilesystem(ctx context.Context, w io.Writer, root string, opts FilesystemOptions, level int) (bytesRead int64, err error) {
	var n int64
	if err := TarZstd(w, level, func(tw *tar.Writer) error {
		var werr error
		n, werr = writeFSTar(ctx, tw, root, opts)
		return werr
	}); err != nil {
		return n, err
	}
	return n, nil
}

// writeFSTar writes the tar entries for root to an existing tar writer and
// returns bytes read. The executor uses it to own the compression layer.
// The walk aborts promptly when ctx is cancelled.
func writeFSTar(ctx context.Context, tw *tar.Writer, root string, opts FilesystemOptions) (int64, error) {
	info, err := os.Lstat(root)
	if err != nil {
		return 0, fmt.Errorf("agent: fs backup: stat %s: %w", root, err)
	}
	var st fsStats
	if !info.IsDir() {
		// Single-file selector: the tar name and the match name are both
		// the base name, so "report.txt" and "*.txt" match it.
		name := filepath.Base(root)
		if err := addFSEntry(tw, root, info, name, name, opts, &st); err != nil {
			return st.bytesRead, err
		}
		return st.bytesRead, nil
	}
	base := filepath.Base(root)
	err = filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil {
			return fmt.Errorf("agent: fs backup: walk %s: %w", path, err)
		}
		rel, err := filepath.Rel(root, path)
		if err != nil {
			return err
		}
		if rel == "." {
			return nil
		}
		// The tar entry keeps the "<base>/<rel>" shape, but globs match
		// the selector-relative path so "stats/*" excludes "<root>/stats".
		arcName := filepath.ToSlash(filepath.Join(base, rel))
		matchName := filepath.ToSlash(rel)
		fi, err := d.Info()
		if err != nil {
			return fmt.Errorf("agent: fs backup: stat %s: %w", path, err)
		}
		return addFSEntry(tw, path, fi, arcName, matchName, opts, &st)
	})
	return st.bytesRead, err
}

// addFSEntry filters one path through the globs and archives it. arcName
// is the tar entry name; matchName is the selector-relative path the
// globs match against (identical for docker volumes and single files).
func addFSEntry(tw *tar.Writer, path string, fi fs.FileInfo, arcName, matchName string, opts FilesystemOptions, st *fsStats) error {
	if !matchGlobs(matchName, fi.IsDir(), opts.Include, opts.Exclude) {
		if fi.IsDir() {
			return filepath.SkipDir
		}
		return nil
	}
	mode := fi.Mode()
	switch {
	case mode.IsDir():
		hdr, err := tar.FileInfoHeader(fi, "")
		if err != nil {
			return fmt.Errorf("agent: fs backup: tar header for %s: %w", path, err)
		}
		hdr.Name = arcName + "/"
		// mod-time/size/perm metadata ride on every header.
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("agent: fs backup: write header: %w", err)
		}
		return nil
	case mode.IsRegular():
		if err := writeFileEntry(tw, path, fi, arcName); err != nil {
			return err
		}
		st.bytesRead += fi.Size()
		st.files++
		return nil
	case mode&fs.ModeSymlink != 0:
		return addSymlinkEntry(tw, path, fi, arcName, opts.Symlink, st)
	default:
		// Sockets, devices, fifos: never archived (could block or leak).
		return nil
	}
}

func writeFileEntry(tw *tar.Writer, path string, fi fs.FileInfo, arcName string) error {
	hdr, err := tar.FileInfoHeader(fi, "")
	if err != nil {
		return fmt.Errorf("agent: fs backup: tar header for %s: %w", path, err)
	}
	hdr.Name = arcName
	if err := tw.WriteHeader(hdr); err != nil {
		return fmt.Errorf("agent: fs backup: write header: %w", err)
	}
	f, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("agent: fs backup: open %s: %w", path, err)
	}
	n, err := io.Copy(tw, f)
	cerr := f.Close()
	if err != nil {
		return fmt.Errorf("agent: fs backup: stream %s: %w", path, err)
	}
	if cerr != nil {
		return fmt.Errorf("agent: fs backup: close %s: %w", path, cerr)
	}
	if n != fi.Size() {
		return fmt.Errorf("agent: fs backup: %s changed during read (stat %d, read %d)", path, fi.Size(), n)
	}
	return nil
}

func addSymlinkEntry(tw *tar.Writer, path string, fi fs.FileInfo, arcName, policy string, st *fsStats) error {
	switch policy {
	case SymlinkSkip:
		return nil
	case SymlinkFollow:
		target, err := os.Stat(path)
		if err != nil {
			return fmt.Errorf("agent: fs backup: follow symlink %s: %w", path, err)
		}
		if !target.Mode().IsRegular() {
			return nil
		}
		if err := writeFileEntry(tw, path, target, arcName); err != nil {
			return err
		}
		st.bytesRead += target.Size()
		st.files++
		return nil
	default: // preserve
		linkTarget, err := os.Readlink(path)
		if err != nil {
			return fmt.Errorf("agent: fs backup: readlink %s: %w", path, err)
		}
		hdr, err := tar.FileInfoHeader(fi, linkTarget)
		if err != nil {
			return fmt.Errorf("agent: fs backup: tar header for %s: %w", path, err)
		}
		hdr.Name = arcName
		if err := tw.WriteHeader(hdr); err != nil {
			return fmt.Errorf("agent: fs backup: write header: %w", err)
		}
		return nil
	}
}

// matchGlobs reports whether matchName (the selector-relative path)
// passes include/exclude filtering. Patterns containing "/" match the
// relative path; bare patterns match the base name at any depth; exclude
// wins over include. Including a directory keeps its whole subtree.
func matchGlobs(matchName string, isDir bool, include, exclude []string) bool {
	for _, pat := range exclude {
		if globMatch(pat, matchName, isDir) {
			return false
		}
	}
	if len(include) == 0 {
		return true
	}
	// Directories on the way to an included file must be kept so the walk
	// descends; a dir passes when any include pattern could match below it.
	for _, pat := range include {
		if globMatch(pat, matchName, isDir) {
			return true
		}
		if isDir && maybeBelow(pat, matchName) {
			return true
		}
	}
	// Including a directory covers its contents.
	for _, pat := range include {
		if includeCovers(pat, matchName) {
			return true
		}
	}
	return false
}

// globMatch reports whether pat matches one path. Patterns with "/" are
// anchored to the selector root ("stats/*" matches "<root>/stats/..."
// only, never "<root>/sub/stats"); bare patterns match the base name at
// any depth. A directory also matches a trailing-"/*" (or "/**") pattern
// whose prefix matches it, so excluding "stats/*" prunes the "stats"
// directory itself instead of leaving an empty shell. A plain file
// pattern never prunes a directory: "config/x" excludes one file, and
// "**/x" excludes files named "x" without pruning every directory.
func globMatch(pat, matchName string, isDir bool) bool {
	if directMatch(pat, matchName) {
		return true
	}
	if !isDir {
		return false
	}
	for _, suffix := range []string{"/**", "/*"} {
		if strings.HasSuffix(pat, suffix) {
			if prefix := strings.TrimSuffix(pat, suffix); prefix != "" && matchPattern(prefix, matchName) {
				return true
			}
		}
	}
	return false
}

// directMatch matches pat against one path without the directory probe:
// anchored patterns against the relative path, bare patterns against the
// base name.
func directMatch(pat, matchName string) bool {
	if strings.Contains(pat, "/") {
		return matchPattern(pat, matchName)
	}
	return matchPattern(pat, path.Base(matchName))
}

// includeCovers reports whether an ancestor directory of matchName
// directly matches pat, in which case the include covers matchName:
// including a directory keeps everything under it. Only direct matches
// count — never the trailing-"/*" probe — so a precise file include such
// as "data/*/db/*.sql" keeps only the matching files, not every sibling
// under an intermediate directory.
func includeCovers(pat, matchName string) bool {
	for dir := matchName; ; {
		idx := strings.LastIndex(dir, "/")
		if idx < 0 {
			return false
		}
		dir = dir[:idx]
		if directMatch(pat, dir) {
			return true
		}
	}
}

// matchPattern matches pat against a slash-separated path. A "**" segment
// crosses any number of directories; every other segment uses path.Match
// (never filepath.Match: on Windows the separator is `\`, so `*` would
// cross `/` and silently drop more than configured). Policy validation
// uses path.Match too, so validation and matching agree on every OS.
func matchPattern(pat, s string) bool {
	if !strings.Contains(pat, "**") {
		ok, _ := path.Match(pat, s)
		return ok
	}
	return matchSegments(strings.Split(pat, "/"), strings.Split(s, "/"))
}

// matchSegments matches split pattern segments against split path
// segments. A segment that is exactly "**" matches zero or more path
// segments; "**" inside a larger segment is just two "*" wildcards.
func matchSegments(pat, s []string) bool {
	if len(pat) == 0 {
		return len(s) == 0
	}
	if pat[0] == "**" {
		if matchSegments(pat[1:], s) {
			return true
		}
		return len(s) > 0 && matchSegments(pat, s[1:])
	}
	if len(s) == 0 {
		return false
	}
	ok, _ := path.Match(pat[0], s[0])
	if !ok {
		return false
	}
	return matchSegments(pat[1:], s[1:])
}

// maybeBelow reports whether pattern pat might match something strictly
// under dir (a selector-relative directory). Bare patterns match base
// names at any depth, so they always descend; every other pattern is
// matched segment by segment against dir, so a wildcard before the last
// segment ("data/*/db/*.sql", "app*/config") still descends into the
// directories it needs.
func maybeBelow(pat, dir string) bool {
	if !strings.Contains(pat, "/") {
		return true
	}
	return matchBelow(strings.Split(pat, "/"), strings.Split(dir, "/"))
}

// matchBelow reports whether pattern segments pat can match dir plus at
// least one more segment — some path strictly under dir. A "**" segment
// matches zero or more segments; any other segment must match the dir
// segment in its position. Segments below dir are still unfixed, so any
// remaining pattern (literal or wildcard) is satisfiable there.
func matchBelow(pat, dir []string) bool {
	if len(dir) == 0 {
		return len(pat) > 0
	}
	if len(pat) == 0 {
		return false
	}
	if pat[0] == "**" {
		return matchBelow(pat[1:], dir) || matchBelow(pat, dir[1:])
	}
	if ok, _ := path.Match(pat[0], dir[0]); !ok {
		return false
	}
	return matchBelow(pat[1:], dir[1:])
}
