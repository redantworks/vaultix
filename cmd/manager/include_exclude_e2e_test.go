package main

import (
	"archive/tar"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/klauspost/compress/zstd"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	agentpkg "github.com/redantworks/vaultix/internal/agent"
	"github.com/redantworks/vaultix/internal/domain"
)

// TestPollFilesystemIncludeExcludeEndToEnd is the regression test for
// silently-ignored policy target include/exclude: a host_filesystem policy
// carries top-level include/exclude, the real manager poll mapping serializes
// them, the agent decodes the poll JSON with its own PollResponse type, and
// the executor's staged tarball honors them.
func TestPollFilesystemIncludeExcludeEndToEnd(t *testing.T) {
	cases := []struct {
		name    string
		include []string
		exclude []string
		// present/absent are selector-relative paths; the tar entries carry
		// a "<base>/" prefix that the test adds.
		present []string
		absent  []string
	}{
		{
			name:    "exclude subtree and bare name",
			exclude: []string{"stats/*", "cache.bin"},
			present: []string{
				"keep.txt",
				"docs/guide.txt",
				"docs/draft.txt",
				"sub/note.txt",
			},
			absent: []string{
				"cache.bin",
				"sub/cache.bin",
				"stats/a.txt",
				"stats/sub/b.txt",
			},
		},
		{
			name:    "include subtree only",
			include: []string{"docs/*"},
			present: []string{
				"docs/guide.txt",
				"docs/draft.txt",
			},
			absent: []string{
				"keep.txt",
				"cache.bin",
				"stats/a.txt",
				"stats/sub/b.txt",
				"sub/note.txt",
				"sub/cache.bin",
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := writeFilterTestTree(t)

			// Real manager mapping: pinned version -> agentJobQueue.Poll.
			r := newProtoRig(t)
			r.policies.versions["p1@3"].Targets = []domain.BackupPolicyTarget{{
				ID: "t1", PolicyID: "p1", Type: domain.TargetHostFilesystem,
				Selector: root, Include: tc.include, Exclude: tc.exclude,
			}}
			r.seedJob(t, "job-1", "ag-1", domain.JobQueued)

			queued, err := r.queue.Poll(context.Background(), "ag-1", 10)
			require.NoError(t, err)
			require.Len(t, queued, 1)
			require.Len(t, queued[0].Targets, 1)

			// Real wire: marshal the poll item and decode it with the
			// agent's own PollResponse type, so option values cross the
			// JSON boundary exactly as in production ([]string on the
			// manager side becomes []any on the agent side).
			rawJob, err := json.Marshal(queued[0])
			require.NoError(t, err)
			var decoded agentpkg.PollResponse
			require.NoError(t, json.Unmarshal(
				[]byte(`{"jobs":[`+string(rawJob)+`],"cancelled_job_ids":[]}`),
				&decoded,
			))
			require.Len(t, decoded.Jobs, 1)
			gotOpts := decoded.Jobs[0].Targets[0].Options
			require.Equal(t, root, decoded.Jobs[0].Targets[0].Selector)
			assertFilterWire(t, gotOpts, "include", tc.include)
			assertFilterWire(t, gotOpts, "exclude", tc.exclude)

			// Real executor on the decoded job.
			exec := &agentpkg.Executor{WorkDir: t.TempDir()}
			arts, err := exec.ExecuteJob(context.Background(), decoded.Jobs[0])
			require.NoError(t, err)
			require.Len(t, arts, 1)
			t.Cleanup(func() { exec.Cleanup(decoded.Jobs[0].ID) })

			entries := listArtifactEntries(t, arts[0].Path)
			require.NotEmpty(t, entries, "artifact must contain the unfiltered files")
			base := filepath.Base(root)
			for _, rel := range tc.present {
				assert.Contains(t, entries, base+"/"+rel, "expected in tarball")
			}
			for _, rel := range tc.absent {
				assert.NotContains(t, entries, base+"/"+rel, "must be filtered out")
			}
		})
	}
}

// TestFilterCapabilityMatchesAgent guards the spelling shared between the
// manager gate and the agent advertisement: a drift would either strand
// filtered jobs or dispatch them to agents that back up the wrong set.
func TestFilterCapabilityMatchesAgent(t *testing.T) {
	assert.Equal(t, agentpkg.CapabilityRelativeGlobs, filterCapability)
	assert.True(t, agentSupportsFilters([]string{agentpkg.CapabilityRelativeGlobs}))
	assert.False(t, agentSupportsFilters(nil), "unknown capabilities must fail closed")
	assert.False(t, agentSupportsFilters([]string{"docker", "mssql"}))
	assert.True(t, versionUsesFilters([]domain.BackupPolicyTarget{{Include: []string{"a"}}}))
	assert.True(t, versionUsesFilters([]domain.BackupPolicyTarget{{Exclude: []string{"b"}}}))
	assert.False(t, versionUsesFilters([]domain.BackupPolicyTarget{{}}))
	assert.False(t, versionUsesFilters(nil))
}

// writeFilterTestTree builds the shared fixture: top-level files, a stats
// subtree with a nested level, a docs subtree, and a sub dir holding both a
// kept file and a bare-name-excluded one.
func writeFilterTestTree(t *testing.T) string {
	t.Helper()
	root := filepath.Join(t.TempDir(), "data")
	files := []string{
		"keep.txt",
		"cache.bin",
		"stats/a.txt",
		"stats/sub/b.txt",
		"docs/guide.txt",
		"docs/draft.txt",
		"sub/note.txt",
		"sub/cache.bin",
	}
	for _, f := range files {
		p := filepath.Join(root, f)
		require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
		require.NoError(t, os.WriteFile(p, []byte("content:"+f), 0o644)) //nolint:gosec // dummy fixture under TempDir
	}
	return root
}

// assertFilterWire checks one decoded option: absent when the policy carries
// nothing, otherwise the exact string list in order.
func assertFilterWire(t *testing.T, opts map[string]any, key string, want []string) {
	t.Helper()
	raw, ok := opts[key]
	if len(want) == 0 {
		assert.NotContains(t, opts, key)
		return
	}
	if !assert.True(t, ok, "decoded poll options must carry %q", key) {
		return
	}
	got, ok := raw.([]any)
	require.True(t, ok, "decoded %q must be a JSON list, got %T", key, raw)
	require.Len(t, got, len(want))
	for i, w := range want {
		assert.Equal(t, w, got[i])
	}
}

// listArtifactEntries decodes a staged unencrypted .tar.zst artifact into
// its tar entry names.
func listArtifactEntries(t *testing.T, path string) map[string]struct{} {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	dec, err := zstd.NewReader(bytes.NewReader(raw))
	require.NoError(t, err)
	defer dec.Close()
	out := map[string]struct{}{}
	tr := tar.NewReader(dec)
	for {
		hdr, err := tr.Next()
		if err == io.EOF {
			return out
		}
		require.NoError(t, err)
		out[hdr.Name] = struct{}{}
		_, err = io.Copy(io.Discard, tr) //nolint:gosec // test drains its own freshly-written artifact
		require.NoError(t, err)
	}
}
