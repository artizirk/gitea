// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"

	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/git/gitrepo"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCatFileBatchPoolReuse(t *testing.T) {
	repo1Path, err := filepath.Abs(filepath.Join(testReposDir, "repo1_bare"))
	require.NoError(t, err)
	t.Cleanup(func() { EvictCatFilePool(repo1Path) })
	repo := gitrepo.RepositoryManaged("test-pool-repo1", repo1Path)

	batch1, err := NewBatch(t.Context(), repo, nil)
	require.NoError(t, err)
	info, err := batch1.QueryInfo("e2129701f1a4d54dc44f03c93bca0a2aec7c5449")
	require.NoError(t, err)
	assert.Equal(t, "blob", info.Type)
	cmd1, ok := batch1.(*catFileBatchCommand)
	require.True(t, ok)
	b1 := cmd1.batch
	require.NotNil(t, b1)
	batch1.Close()

	// Next batch for the same managed repo should reuse the exact same communicator.
	batch2, err := NewBatch(t.Context(), repo, nil)
	require.NoError(t, err)
	info, err = batch2.QueryInfo("e2129701f1a4d54dc44f03c93bca0a2aec7c5449")
	require.NoError(t, err)
	assert.Equal(t, "blob", info.Type)
	cmd2, ok := batch2.(*catFileBatchCommand)
	require.True(t, ok)
	b2 := cmd2.batch
	assert.Same(t, b1, b2)
	batch2.Close()

	// Unmanaged repos must not be pooled.
	unmanaged := gitrepo.RepositoryUnmanaged(repo1Path)
	assert.False(t, isPoolableRepo(unmanaged))
}

func TestCatFileBatchPoolPathReplacement(t *testing.T) {
	tmp := t.TempDir()
	pathA := filepath.Join(tmp, "repo.git")
	pathMoved := filepath.Join(tmp, "repo-old.git")
	t.Cleanup(func() {
		EvictCatFilePool(pathA)
		EvictCatFilePool(pathMoved)
	})

	repoA := gitrepo.RepositoryManaged("test-pool-replace", pathA)
	require.NoError(t, InitRepository(t.Context(), repoA, "sha1", "main"))
	require.NoError(t, ForceFastImport(t.Context(), repoA, []FastImportCommand{{Ref: "refs/heads/main", Message: "first"}}))

	batch1, err := NewBatch(t.Context(), repoA, nil)
	require.NoError(t, err)
	info1, err := batch1.QueryInfo("refs/heads/main")
	require.NoError(t, err)
	batch1.Close()

	// Rename directory out of the way (even without explicit eviction, SameFile must catch it)
	// and initialize a completely different repository at the same path.
	require.NoError(t, os.Rename(pathA, pathMoved))
	require.NoError(t, InitRepositoryLocal(t.Context(), pathA, true, "sha1", "main"))
	require.NoError(t, ForceFastImport(t.Context(), repoA, []FastImportCommand{{Ref: "refs/heads/main", Message: "second"}}))

	batch2, err := NewBatch(t.Context(), repoA, nil)
	require.NoError(t, err)
	defer batch2.Close()
	info2, err := batch2.QueryInfo("refs/heads/main")
	require.NoError(t, err)
	assert.NotEqual(t, info1.ID, info2.ID)
}

func TestCatFileBatchPoolPartialReadNotPooled(t *testing.T) {
	tmp := t.TempDir()
	repoPath := filepath.Join(tmp, "large-blob.git")
	t.Cleanup(func() { EvictCatFilePool(repoPath) })

	repo := gitrepo.RepositoryManaged("test-pool-partial", repoPath)
	require.NoError(t, InitRepository(t.Context(), repo, "sha1", "main"))

	// Write a 256 KiB blob (larger than the 32 KiB bufio.Reader buffer).
	largeContent := bytes.Repeat([]byte("a"), 256*1024)
	oidStr, _, cmdErr := gitcmd.NewCommand("hash-object", "-w", "--stdin").
		WithRepo(repo).
		WithStdinBytes(largeContent).
		RunStdString(t.Context())
	require.NoError(t, cmdErr)
	oid := string(bytes.TrimSpace([]byte(oidStr)))

	batch1, err := NewBatch(t.Context(), repo, nil)
	require.NoError(t, err)
	info, rd, err := batch1.QueryContent(oid)
	require.NoError(t, err)
	assert.EqualValues(t, len(largeContent), info.Size)

	// Read only a small prefix and close without draining the rest.
	buf := make([]byte, 32*1024)
	_, err = io.ReadFull(rd, buf)
	require.NoError(t, err)
	cmd1, ok := batch1.(*catFileBatchCommand)
	require.True(t, ok)
	b1 := cmd1.batch
	batch1.Close()

	// Process must have been closed, not repooled, and the next batch must work cleanly.
	assert.False(t, b1.isAlive())

	batch2, err := NewBatch(t.Context(), repo, nil)
	require.NoError(t, err)
	defer batch2.Close()
	info2, err := batch2.QueryInfo(oid)
	require.NoError(t, err)
	assert.Equal(t, oid, info2.ID)
}

func TestCatFileBatchPoolCancelAndMustClose(t *testing.T) {
	repo1Path, err := filepath.Abs(filepath.Join(testReposDir, "repo1_bare"))
	require.NoError(t, err)
	t.Cleanup(func() { EvictCatFilePool(repo1Path) })
	repo := gitrepo.RepositoryManaged("test-pool-cancel", repo1Path)

	// Context cancellation kills the checked-out process and does not repool it.
	ctx, cancel := context.WithCancel(t.Context())
	batch, err := NewBatch(ctx, repo, nil)
	require.NoError(t, err)
	_, err = batch.QueryInfo("e2129701f1a4d54dc44f03c93bca0a2aec7c5449")
	require.NoError(t, err)
	cmd, ok := batch.(*catFileBatchCommand)
	require.True(t, ok)
	comm := cmd.batch
	cancel()
	batch.Close()
	assert.False(t, comm.isAlive())

	// MustClose terminates the process and evicts the repo from the pool.
	gitRepo, err := OpenRepository(t.Context(), repo)
	require.NoError(t, err)
	b, done, err := gitRepo.CatFileBatch()
	require.NoError(t, err)
	_, err = b.QueryInfo("e2129701f1a4d54dc44f03c93bca0a2aec7c5449")
	require.NoError(t, err)
	done()
	gitRepo.MustClose()

	globalCatFilePool.mu.Lock()
	_, stillPooled := globalCatFilePool.byRepo[filepath.Clean(repo1Path)]
	globalCatFilePool.mu.Unlock()
	assert.False(t, stillPooled)
}

func TestDetectObjectFormatOverridesCache(t *testing.T) {
	tmp := t.TempDir()
	repoPath := filepath.Join(tmp, "sha256.git")
	require.NoError(t, InitRepositoryLocal(t.Context(), repoPath, true, "sha256", "main"))

	gitRepo, err := OpenRepositoryLocal(t.Context(), repoPath)
	require.NoError(t, err)
	defer gitRepo.Close()

	// Simulate a stale DB value pre-populated as sha1.
	gitRepo.objectFormatCache = Sha1ObjectFormat
	detected, err := gitRepo.DetectObjectFormat(t.Context())
	require.NoError(t, err)
	assert.Equal(t, Sha256ObjectFormat, detected)
	assert.Equal(t, Sha256ObjectFormat, gitRepo.objectFormatCache)
}

func TestCatFileBatchPoolEmptyTreeNoHang(t *testing.T) {
	tmp := t.TempDir()
	repoPath := filepath.Join(tmp, "empty-tree.git")
	t.Cleanup(func() { EvictCatFilePool(repoPath) })

	repo := gitrepo.RepositoryManaged("test-pool-empty-tree", repoPath)
	require.NoError(t, InitRepository(t.Context(), repo, "sha1", "main"))
	require.NoError(t, ForceFastImport(t.Context(), repo, []FastImportCommand{{Ref: "refs/heads/main", Message: "empty"}}))

	batch, err := NewBatch(t.Context(), repo, nil)
	require.NoError(t, err)
	// Empty tree SHA-1: 4b825dc642cb6eb9a060e54bf8d69288fbee4904 (size 0 + trailing LF).
	// Consume the LF directly from the underlying respReader so countingBufferedReader still sees
	// remaining == 1 with Buffered() == 0, reproducing the former blocking Peek(1) hang on Close().
	info, _, err := batch.QueryContent("4b825dc642cb6eb9a060e54bf8d69288fbee4904")
	require.NoError(t, err)
	assert.Zero(t, info.Size)
	cmd, ok := batch.(*catFileBatchCommand)
	require.True(t, ok)
	_, err = cmd.batch.respReader.Discard(1)
	require.NoError(t, err)
	assert.Zero(t, cmd.batch.respReader.Buffered())
	batch.Close()
}
