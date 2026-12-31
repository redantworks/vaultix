package agent

import (
	"archive/tar"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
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
// the selector root ("stats/*", "data/nested/a.db"), plus the bare base
// name at any depth ("cache.bin"). A bare "*" never crosses "/"; a "**"
// segment crosses any number of directories ("data/**" is the whole
// subtree, "**/*.log" matches at any depth). Empty include means
// everything; exclude wins over include.
type FilesystemOptions struct {
	Include []string
	Exclude []string
	Symlink string // preserve (default) | follow | skip
}

// ParseFilesystemOptions decodes target options. Unknown keys are ignored;
// unknown symlink values are rejected.
func ParseFilesystemOptions(opts map[string]any) (FilesystemOptions, error) {
	var out FilesystemOptions
	var err error
	if out.Include, err = stringList(opts, "include"); err != nil {
		return out, err
	}
	if out.Exclude, err = stringList(opts, "exclude"); err != nil {
		return out, err
	}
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
// passes include/exclude filtering. Patterns match the relative path and
// the base name; exclude wins over include.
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
	return false
}

func globMatch(pat, matchName string, isDir bool) bool {
	for _, cand := range []string{matchName, filepath.Base(matchName)} {
		if matchPattern(pat, cand) {
			return true
		}
		// "dir/*" style patterns also match the dir itself.
		if isDir {
			if matchPattern(pat, cand+"/x") {
				return true
			}
		}
	}
	return false
}

// matchPattern matches pat against a slash-separated path. A "**" segment
// crosses any number of directories; every other segment uses
// filepath.Match, where "*" never crosses "/".
func matchPattern(pat, s string) bool {
	if !strings.Contains(pat, "**") {
		ok, _ := filepath.Match(pat, s)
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
	ok, _ := filepath.Match(pat[0], s[0])
	if !ok {
		return false
	}
	return matchSegments(pat[1:], s[1:])
}

// maybeBelow reports whether pattern pat might match something under dir
// (a selector-relative directory). It treats the pattern's literal prefix
// (up to the first meta char) as a path hint: if dir is that hint or an
// ancestor of it, descend. Patterns without "/" match base names at any
// depth, so they always descend; "**" spans directories, so anything at
// or under its prefix descends too.
func maybeBelow(pat, dir string) bool {
	if !strings.Contains(pat, "/") {
		return true
	}
	if idx := strings.Index(pat, "**"); idx >= 0 {
		prefix := strings.TrimSuffix(pat[:idx], "/")
		if prefix == "" || strings.ContainsAny(prefix, "*?[\\") {
			return true
		}
		return dir == prefix || strings.HasPrefix(prefix, dir+"/") || strings.HasPrefix(dir, prefix+"/")
	}
	meta := strings.IndexAny(pat, "*?[\\")
	literal := pat
	if meta >= 0 {
		literal = pat[:meta]
	}
	literal = strings.TrimSuffix(literal, "/")
	if literal == "" {
		return true
	}
	return dir == literal || strings.HasPrefix(literal, dir+"/")
}
