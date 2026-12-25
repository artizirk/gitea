// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"path/filepath"
	"testing"

	"gitea.dev/modules/git/gitrepo"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCatFileBatchPoolReuse(t *testing.T) {
	repo1Path, err := filepath.Abs(filepath.Join(testReposDir, "repo1_bare"))
	require.NoError(t, err)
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
