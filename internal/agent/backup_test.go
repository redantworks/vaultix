package agent

import (
	"archive/tar"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/klauspost/compress/zstd"
	"github.com/moby/moby/api/types/volume"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// listTarZstd decodes a tar+zstd stream into name->content for assertions.
func listTarZstd(t *testing.T, raw []byte) map[string]tar.Header {
	t.Helper()
	dec, err := zstd.NewReader(bytes.NewReader(raw))
	require.NoError(t, err)
	defer dec.Close()
	tr := tar.NewReader(dec)
	out := map[string]tar.Header{}
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		out[hdr.Name] = *hdr
		_, err = io.Copy(io.Discard, tr) //nolint:gosec // test drains its own freshly-written artifact
		require.NoError(t, err)
	}
}

func writeTestTree(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "keep.txt"), []byte("keep"), 0o640)) //nolint:gosec // tree mixes modes deliberately; TempDir fixture
	require.NoError(t, os.WriteFile(filepath.Join(root, "skip.log"), []byte("skip"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "sub", "data.bin"), []byte("data"), 0o600))
	require.NoError(t, os.Symlink("keep.txt", filepath.Join(root, "link.txt")))
	require.NoError(t, os.Symlink("sub", filepath.Join(root, "dirlink")))
	return root
}

func TestFilesystemRoundTripGlobs(t *testing.T) {
	root := writeTestTree(t)
	var buf bytes.Buffer
	n, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{
		Include: []string{"*.txt"},
		Exclude: []string{"skip*"},
		Symlink: SymlinkSkip,
	}, 1)
	require.NoError(t, err)
	assert.Equal(t, int64(len("keep")), n, "only keep.txt content is read")

	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/keep.txt")
	assert.NotContains(t, entries, base+"/skip.log")
	assert.NotContains(t, entries, base+"/sub/data.bin")
	assert.NotContains(t, entries, base+"/link.txt")
}

func TestFilesystemExcludeWins(t *testing.T) {
	root := writeTestTree(t)
	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Exclude: []string{"*"}}, 1)
	require.NoError(t, err)
	assert.Empty(t, listTarZstd(t, buf.Bytes()))
}

func TestFilesystemExcludeRelativeStats(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "keep.txt"), []byte("keep"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.MkdirAll(filepath.Join(root, "stats", "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "stats", "a.txt"), []byte("a"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "stats", "sub", "b.txt"), []byte("b"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.MkdirAll(filepath.Join(root, "data"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "f.txt"), []byte("f"), 0o644)) //nolint:gosec // dummy fixture under TempDir

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Exclude: []string{"stats/*"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/keep.txt")
	assert.Contains(t, entries, base+"/data/f.txt")
	assert.NotContains(t, entries, base+"/stats/a.txt")
	assert.NotContains(t, entries, base+"/stats/sub/b.txt", "stats/* prunes the whole subtree, however deep")
}

func TestFilesystemExcludeAnchoredToRoot(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{
		"keep.txt",
		"stats/a.txt",
		"stats/sub/b.txt",
		"sub/note.txt",
		"sub/stats/c.txt",
		"sub/stats/deep/d.txt",
	} {
		p := filepath.Join(root, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	}

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Exclude: []string{"stats/*"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/keep.txt")
	assert.Contains(t, entries, base+"/sub/note.txt")
	assert.Contains(t, entries, base+"/sub/stats/c.txt", "anchored exclude must not prune a nested same-named directory")
	assert.Contains(t, entries, base+"/sub/stats/deep/d.txt")
	assert.Contains(t, entries, base+"/sub/stats/", "nested same-named directory itself is kept")
	assert.NotContains(t, entries, base+"/stats/a.txt")
	assert.NotContains(t, entries, base+"/stats/sub/b.txt")
	assert.NotContains(t, entries, base+"/stats/", "top-level stats dir is pruned, not left as an empty shell")
}

func TestFilesystemExcludeDoublestarAnchored(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{
		"other.txt",
		"data/a.txt",
		"sub/data/keep.txt",
	} {
		p := filepath.Join(root, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	}

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Exclude: []string{"data/**"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/other.txt")
	assert.Contains(t, entries, base+"/sub/data/keep.txt", "data/** covers <root>/data only, not a nested data dir")
	assert.NotContains(t, entries, base+"/data/a.txt")
}

func TestFilesystemExcludeLiteralFileKeepsSiblings(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{
		"config/x",
		"config/y.txt",
		"other.txt",
	} {
		p := filepath.Join(root, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	}

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Exclude: []string{"config/x"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/config/y.txt", "excluding one file must not prune its directory")
	assert.Contains(t, entries, base+"/config/")
	assert.Contains(t, entries, base+"/other.txt")
	assert.NotContains(t, entries, base+"/config/x")
}

func TestFilesystemExcludeDoublestarFileKeepsTree(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{
		"a/x",
		"a/keep.txt",
		"b/c/x",
		"b/c/keep2.txt",
	} {
		p := filepath.Join(root, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	}

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Exclude: []string{"**/x"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/a/keep.txt", "**/x excludes files named x, not every directory")
	assert.Contains(t, entries, base+"/b/c/keep2.txt")
	assert.Contains(t, entries, base+"/a/")
	assert.Contains(t, entries, base+"/b/c/")
	assert.NotContains(t, entries, base+"/a/x")
	assert.NotContains(t, entries, base+"/b/c/x")
}

func TestFilesystemIncludeWildcardMidPattern(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{
		"data/x/db/a.sql",
		"data/x/db/note.txt",
		"data/y/db/b.sql",
		"data/z/other/c.sql",
		"top.sql",
	} {
		p := filepath.Join(root, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	}

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Include: []string{"data/*/db/*.sql"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/data/x/db/a.sql", "mid-pattern wildcards must descend into data/x")
	assert.Contains(t, entries, base+"/data/y/db/b.sql")
	assert.NotContains(t, entries, base+"/data/x/db/note.txt", "precise file includes keep only matches")
	assert.NotContains(t, entries, base+"/data/z/other/c.sql")
	assert.NotContains(t, entries, base+"/top.sql")
}

func TestFilesystemIncludeWildcardDirPrefix(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{
		"app1/config/a.conf",
		"app1/other.txt",
		"app2/config/b.conf",
		"root.txt",
	} {
		p := filepath.Join(root, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	}

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Include: []string{"app*/config"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/app1/config/a.conf", "app*/config must descend into app1")
	assert.Contains(t, entries, base+"/app2/config/b.conf")
	assert.NotContains(t, entries, base+"/app1/other.txt")
	assert.NotContains(t, entries, base+"/root.txt")
}

func TestFilesystemIncludeDirCoversContents(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{
		"docs/a.txt",
		"docs/sub/b.txt",
		"other.txt",
	} {
		p := filepath.Join(root, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	}

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Include: []string{"docs"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/docs/a.txt", "including a directory keeps its whole subtree")
	assert.Contains(t, entries, base+"/docs/sub/b.txt")
	assert.NotContains(t, entries, base+"/other.txt")
}

func TestFilesystemSlashPatternsNormalized(t *testing.T) {
	for _, pat := range []string{"stats/", "/stats", "/stats/", "  stats/*  "} {
		t.Run(pat, func(t *testing.T) {
			root := t.TempDir()
			for _, f := range []string{"keep.txt", "stats/a.txt"} {
				p := filepath.Join(root, f)
				require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
				require.NoError(t, os.WriteFile(p, []byte("x"), 0o644)) //nolint:gosec // dummy fixture under TempDir
			}

			// Production path: the executor parses poll-wire options, which
			// normalizes slashes and drops blanks.
			opts, err := ParseFilesystemOptions(map[string]any{"exclude": []any{pat, "  ", "/"}})
			require.NoError(t, err)
			var buf bytes.Buffer
			_, err = BackupFilesystem(context.Background(), &buf, root, opts, 1)
			require.NoError(t, err)
			entries := listTarZstd(t, buf.Bytes())
			base := filepath.Base(root)
			assert.Contains(t, entries, base+"/keep.txt")
			assert.NotContains(t, entries, base+"/stats/a.txt", "pattern %q must filter like its trimmed form", pat)
		})
	}
}

func TestFilesystemExcludeBaseNameAtAnyDepth(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(root, "cache.bin"), []byte("c0"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.MkdirAll(filepath.Join(root, "sub"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "sub", "cache.bin"), []byte("c1"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "keep.txt"), []byte("keep"), 0o644)) //nolint:gosec // dummy fixture under TempDir

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Exclude: []string{"cache.bin"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/keep.txt")
	assert.NotContains(t, entries, base+"/cache.bin")
	assert.NotContains(t, entries, base+"/sub/cache.bin", "bare names match at any depth")
}

func TestFilesystemNestedIncludeDescends(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "data", "nested"), 0o755))
	require.NoError(t, os.MkdirAll(filepath.Join(root, "data", "other"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "nested", "a.db"), []byte("a"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "other", "b.db"), []byte("b"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "top.txt"), []byte("top"), 0o644)) //nolint:gosec // dummy fixture under TempDir

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Include: []string{"data/nested/*"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/data/nested/a.db")
	assert.NotContains(t, entries, base+"/data/other/b.db")
	assert.NotContains(t, entries, base+"/top.txt")
}

func TestFilesystemExcludePrecedenceOverRelativeInclude(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "docs"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "docs", "keep.txt"), []byte("k"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "docs", "draft.txt"), []byte("d"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "other.log"), []byte("o"), 0o644)) //nolint:gosec // dummy fixture under TempDir

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{
		Include: []string{"*.txt"},
		Exclude: []string{"docs/draft.txt"},
	}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/docs/keep.txt")
	assert.NotContains(t, entries, base+"/docs/draft.txt", "exclude wins over include")
	assert.NotContains(t, entries, base+"/other.log")
}

func TestFilesystemDoublestarRecursiveExclude(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "data", "sub", "deep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "a.txt"), []byte("a"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "sub", "b.txt"), []byte("b"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "sub", "deep", "c.txt"), []byte("c"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "other.txt"), []byte("o"), 0o644)) //nolint:gosec // dummy fixture under TempDir

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Exclude: []string{"data/**"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/other.txt")
	assert.NotContains(t, entries, base+"/data/a.txt")
	assert.NotContains(t, entries, base+"/data/sub/b.txt")
	assert.NotContains(t, entries, base+"/data/sub/deep/c.txt", "data/** spans multiple levels")
}

func TestFilesystemDoublestarSpansMidTree(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "data", "sub", "deep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "a.txt"), []byte("a"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "sub", "deep", "c.txt"), []byte("c"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "sub", "deep", "keep.log"), []byte("k"), 0o644)) //nolint:gosec // dummy fixture under TempDir

	// ** crosses directories without pruning the top: only the deep .txt goes.
	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Exclude: []string{"**/deep/*.txt"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/data/a.txt")
	assert.Contains(t, entries, base+"/data/sub/deep/keep.log")
	assert.NotContains(t, entries, base+"/data/sub/deep/c.txt")
}

func TestFilesystemDoublestarIncludeDescends(t *testing.T) {
	root := t.TempDir()
	require.NoError(t, os.MkdirAll(filepath.Join(root, "data", "sub", "deep"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "a.txt"), []byte("a"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "data", "sub", "deep", "c.txt"), []byte("c"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.WriteFile(filepath.Join(root, "other.txt"), []byte("o"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	base := filepath.Base(root)

	var scoped bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &scoped, root, FilesystemOptions{Include: []string{"data/**/*.txt"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, scoped.Bytes())
	assert.Contains(t, entries, base+"/data/a.txt")
	assert.Contains(t, entries, base+"/data/sub/deep/c.txt")
	assert.NotContains(t, entries, base+"/other.txt")

	var anywhere bytes.Buffer
	_, err = BackupFilesystem(context.Background(), &anywhere, root, FilesystemOptions{Include: []string{"**/*.txt"}}, 1)
	require.NoError(t, err)
	entries = listTarZstd(t, anywhere.Bytes())
	assert.Contains(t, entries, base+"/data/a.txt")
	assert.Contains(t, entries, base+"/data/sub/deep/c.txt")
	assert.Contains(t, entries, base+"/other.txt", "leading ** reaches every directory")
}

func TestFilesystemSingleFileMatchesBaseName(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "report.txt")
	require.NoError(t, os.WriteFile(p, []byte("r"), 0o644)) //nolint:gosec // dummy fixture under TempDir

	var excluded bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &excluded, p, FilesystemOptions{Exclude: []string{"report.txt"}}, 1)
	require.NoError(t, err)
	assert.Empty(t, listTarZstd(t, excluded.Bytes()), "single-file selector matches its base name")

	var included bytes.Buffer
	_, err = BackupFilesystem(context.Background(), &included, p, FilesystemOptions{Include: []string{"*.txt"}}, 1)
	require.NoError(t, err)
	assert.Contains(t, listTarZstd(t, included.Bytes()), "report.txt")
}

func TestDockerVolumeExcludeRelativeStats(t *testing.T) {
	data := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(data, "keep.txt"), []byte("k"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	require.NoError(t, os.MkdirAll(filepath.Join(data, "stats"), 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(data, "stats", "a.txt"), []byte("a"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	resolver := stubVolumeResolver{vol: DiscoveredVolume{
		Name: "vol", Driver: "local", Mountpoint: data,
	}}
	var buf bytes.Buffer
	_, err := BackupDockerVolume(t.Context(), &buf, "vol", DockerVolumeOptions{
		Exclude: []string{"stats/*"},
	}, 1, resolver)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	assert.Contains(t, entries, "keep.txt")
	assert.NotContains(t, entries, "stats/a.txt")
}

func TestFilesystemSymlinkPolicies(t *testing.T) {
	root := writeTestTree(t)
	base := filepath.Base(root)

	var preserved bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &preserved, root, FilesystemOptions{Symlink: SymlinkPreserve}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, preserved.Bytes())
	link := entries[base+"/link.txt"]
	assert.Equal(t, byte(tar.TypeSymlink), link.Typeflag)
	assert.Equal(t, "keep.txt", link.Linkname)

	var followed bytes.Buffer
	_, err = BackupFilesystem(context.Background(), &followed, root, FilesystemOptions{Symlink: SymlinkFollow}, 1)
	require.NoError(t, err)
	entries = listTarZstd(t, followed.Bytes())
	link = entries[base+"/link.txt"]
	assert.Equal(t, byte(tar.TypeReg), link.Typeflag, "followed link archives target content")

	var skipped bytes.Buffer
	_, err = BackupFilesystem(context.Background(), &skipped, root, FilesystemOptions{Symlink: SymlinkSkip}, 1)
	require.NoError(t, err)
	assert.NotContains(t, listTarZstd(t, skipped.Bytes()), base+"/link.txt")
}

func TestFilesystemPreservesMetadata(t *testing.T) {
	root := t.TempDir()
	p := filepath.Join(root, "f.txt")
	require.NoError(t, os.WriteFile(p, []byte("x"), 0o640)) //nolint:gosec // mode 0640 is asserted by the metadata test below
	mtime := time.Date(2024, 1, 2, 3, 4, 5, 0, time.UTC)
	require.NoError(t, os.Chtimes(p, mtime, mtime))

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, p, FilesystemOptions{}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	hdr := entries["f.txt"]
	assert.Equal(t, int64(0o640), int64(hdr.Mode&0o777))
	assert.True(t, hdr.ModTime.Equal(mtime), "mtime preserved, got %v", hdr.ModTime)
	assert.Equal(t, int64(1), hdr.Size)
}

func TestFilesystemMissingRoot(t *testing.T) {
	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, filepath.Join(t.TempDir(), "nope"), FilesystemOptions{}, 1)
	require.ErrorContains(t, err, "stat")
}

func TestParseFilesystemOptionsNormalizesPatterns(t *testing.T) {
	opts, err := ParseFilesystemOptions(map[string]any{
		"include": []any{"docs/", "  ", "/"},
		"exclude": []any{"/stats/*", "cache.bin"},
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"docs"}, opts.Include)
	assert.Equal(t, []string{"stats/*", "cache.bin"}, opts.Exclude)
}

func TestParseFilesystemOptionsRejectsBadSymlink(t *testing.T) {
	_, err := ParseFilesystemOptions(map[string]any{"symlink": "explode"})
	require.ErrorContains(t, err, "symlink")
	_, err = ParseFilesystemOptions(map[string]any{"include": "notalist"})
	require.ErrorContains(t, err, "include")
	opts, err := ParseFilesystemOptions(nil)
	require.NoError(t, err)
	assert.Equal(t, SymlinkPreserve, opts.Symlink)
}

func TestDockerVolumeBackup(t *testing.T) {
	// No daemon here: fake resolver points the volume at a temp dir.
	data := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(data, "pg.bin"), []byte("voldata"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	resolver := stubVolumeResolver{vol: DiscoveredVolume{
		Name: "pgdata", Driver: "local", Mountpoint: data, Labels: map[string]string{"app": "db"},
	}}
	var buf bytes.Buffer
	n, err := BackupDockerVolume(t.Context(), &buf, "pgdata", DockerVolumeOptions{}, 1, resolver)
	require.NoError(t, err)
	assert.Equal(t, int64(len("voldata")), n)
	entries := listTarZstd(t, buf.Bytes())
	assert.Contains(t, entries, "vaultix-volume.json")
	assert.Contains(t, entries, "pg.bin")
	assert.Contains(t, readTarEntry(t, buf.Bytes(), "vaultix-volume.json"), `"name":"pgdata"`)
	assert.Contains(t, readTarEntry(t, buf.Bytes(), "vaultix-volume.json"), `"driver":"local"`)
}

// readTarEntry returns the content of one entry in a tar+zstd stream.
func readTarEntry(t *testing.T, raw []byte, name string) string {
	t.Helper()
	dec, err := zstd.NewReader(bytes.NewReader(raw))
	require.NoError(t, err)
	defer dec.Close()
	tr := tar.NewReader(dec)
	for {
		hdr, err := tr.Next()
		require.NoError(t, err)
		content, err := io.ReadAll(tr)
		require.NoError(t, err)
		if hdr.Name == name {
			return string(content)
		}
	}
}

func TestDockerVolumeMissing(t *testing.T) {
	resolver := stubVolumeResolver{err: assert.AnError}
	var buf bytes.Buffer
	_, err := BackupDockerVolume(t.Context(), &buf, "ghost", DockerVolumeOptions{}, 1, resolver)
	require.Error(t, err)
}

func TestDockerVolumeResolver(t *testing.T) {
	fake := &fakeLister{volumes: []volume.Volume{{
		Name: "shop_data", Driver: "local", Mountpoint: "/mnt/shop_data",
	}}}
	r := &DockerVolumeResolver{Lister: fake}
	vol, err := r.ResolveVolume(context.Background(), "shop_data")
	require.NoError(t, err)
	assert.Equal(t, "/mnt/shop_data", vol.Mountpoint)
	_, err = r.ResolveVolume(context.Background(), "ghost")
	require.ErrorContains(t, err, "not found")

	_, err = (&DockerVolumeResolver{}).ResolveVolume(context.Background(), "x")
	require.ErrorContains(t, err, "no docker client")
	var nilRes *DockerVolumeResolver
	_, err = nilRes.ResolveVolume(context.Background(), "x")
	require.ErrorContains(t, err, "no docker client")
}

func TestParseDockerVolumeOptions(t *testing.T) {
	opts, err := ParseDockerVolumeOptions(map[string]any{"include": []any{"*.db"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"*.db"}, opts.Include)
	assert.Equal(t, SymlinkPreserve, opts.Symlink)
	_, err = ParseDockerVolumeOptions(map[string]any{"symlink": "bogus"})
	require.Error(t, err)
}

func TestStringListRejectsNonStringElement(t *testing.T) {
	_, err := ParseFilesystemOptions(map[string]any{"exclude": []any{"ok", 42}})
	require.ErrorContains(t, err, "exclude[1]")
}

type stubVolumeResolver struct {
	vol DiscoveredVolume
	err error
}

func (s stubVolumeResolver) ResolveVolume(_ context.Context, name string) (DiscoveredVolume, error) {
	if s.err != nil {
		return DiscoveredVolume{}, s.err
	}
	if name != s.vol.Name {
		return DiscoveredVolume{}, assert.AnError
	}
	return s.vol, nil
}

// TestMatchPatternStarNeverCrossesSlash pins the documented rule that a bare
// "*" never crosses "/". The matcher must use path.Match (not filepath.Match,
// whose separator is `\` on Windows, letting `*` span directories and
// silently drop more than configured). On Linux both matchers agree, so this
// only fails on Windows with the wrong matcher — that is the regression it
// guards, since the release workflow ships a Windows agent.
func TestMatchPatternStarNeverCrossesSlash(t *testing.T) {
	cases := []struct {
		pattern string
		path    string
		want    bool
	}{
		{"config/*.json", "config/app.json", true},
		{"config/*.json", "config/sub/nested.json", false},
		{"config/?.json", "config/a.json", true},
		{"config/?.json", "config/sub/a.json", false},
		{"data/*/db/*.sql", "data/x/db/a.sql", true},
		{"data/*/db/*.sql", "data/x/y/db/a.sql", false},
		{"*", "top.txt", true},
		{"*", "sub/note.txt", false},
		{"**/*.log", "deep/nested/app.log", true},
		{"data/**", "data/sub/deep/c.txt", true},
	}
	for _, tc := range cases {
		assert.Equal(t, tc.want, matchPattern(tc.pattern, tc.path),
			"matchPattern(%q, %q)", tc.pattern, tc.path)
	}
}

func TestFilesystemExcludeStarDoesNotCrossDirectories(t *testing.T) {
	root := t.TempDir()
	for _, f := range []string{
		"config/app.json",
		"config/sub/nested.json",
		"config/sub/deep/deeper.json",
		"keep.txt",
	} {
		p := filepath.Join(root, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("x"), 0o644)) //nolint:gosec // dummy fixture under TempDir
	}

	var buf bytes.Buffer
	_, err := BackupFilesystem(context.Background(), &buf, root, FilesystemOptions{Exclude: []string{"config/*.json"}}, 1)
	require.NoError(t, err)
	entries := listTarZstd(t, buf.Bytes())
	base := filepath.Base(root)
	assert.Contains(t, entries, base+"/keep.txt")
	assert.NotContains(t, entries, base+"/config/app.json")
	assert.Contains(t, entries, base+"/config/sub/nested.json", "`*` must not cross `/`: nested files stay backed up")
	assert.Contains(t, entries, base+"/config/sub/deep/deeper.json")
}
