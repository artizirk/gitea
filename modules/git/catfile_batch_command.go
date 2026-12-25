// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"context"
	"strings"

	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
)

// catFileBatchCommand implements the CatFileBatch interface using the "cat-file --batch-command" command
// ref: https://git-scm.com/docs/git-cat-file#Documentation/git-cat-file.txt---batch-command
type catFileBatchCommand struct {
	ctx     context.Context
	repo    RepositoryFacade
	env     []string
	batch   *catFileBatchCommunicator
	pooled  bool
	tainted bool
}

func (b *catFileBatchCommand) getBatch(callerInfo string) *catFileBatchCommunicator {
	if b.batch != nil {
		return b.batch
	}
	if len(b.env) == 0 && isPoolableRepo(b.repo) {
		b.batch = globalCatFilePool.get(b.repo, callerInfo)
		b.pooled = true
		return b.batch
	}
	b.batch = newCatFileBatch(b.ctx, b.repo, gitcmd.NewCommand("cat-file", "--batch-command").WithEnv(b.env).WithParentCallerInfo(callerInfo))
	return b.batch
}

func (b *catFileBatchCommand) Context() context.Context {
	return b.ctx
}

func (b *catFileBatchCommand) QueryContent(obj string) (*CatFileObject, BufferedReader, error) {
	if strings.Contains(obj, "\n") {
		setting.PanicInDevOrTesting("invalid object name with newline: %q", obj)
	}
	batch := b.getBatch(util.CallerFuncName(1))
	_, err := batch.reqWriter.Write([]byte("contents " + obj + "\n"))
	if err != nil {
		b.tainted = true
		return nil, nil, err
	}
	info, err := catFileBatchParseInfoLine(batch.respReader)
	if err != nil {
		if !IsErrNotExist(err) {
			b.tainted = true
		}
		return nil, nil, err
	}
	return info, batch.respReader, nil
}

func (b *catFileBatchCommand) QueryInfo(obj string) (*CatFileObject, error) {
	if strings.Contains(obj, "\n") {
		setting.PanicInDevOrTesting("invalid object name with newline: %q", obj)
	}
	batch := b.getBatch(util.CallerFuncName(1))
	_, err := batch.reqWriter.Write([]byte("info " + obj + "\n"))
	if err != nil {
		b.tainted = true
		return nil, err
	}
	info, err := catFileBatchParseInfoLine(batch.respReader)
	if err != nil && !IsErrNotExist(err) {
		b.tainted = true
	}
	return info, err
}

func (b *catFileBatchCommand) Close() {
	if b.batch != nil {
		if b.pooled && !b.tainted {
			globalCatFilePool.put(b.repo, b.batch)
		} else {
			b.batch.Close()
		}
		b.batch = nil
		b.pooled = false
		b.tainted = false
	}
}
