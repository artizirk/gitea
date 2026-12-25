// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package git

import (
	"context"
	"os"
	"strings"
	"time"

	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/setting"
	"gitea.dev/modules/util"
)

// countingBufferedReader tracks how many bytes of a cat-file content response
// (object size + trailing LF) remain unread so the pool never reuses a misaligned stream.
type countingBufferedReader struct {
	BufferedReader
	remaining int64
}

func (r *countingBufferedReader) Read(p []byte) (int, error) {
	n, err := r.BufferedReader.Read(p)
	r.remaining -= int64(n)
	return n, err
}

func (r *countingBufferedReader) Discard(n int) (int, error) {
	d, err := r.BufferedReader.Discard(n)
	r.remaining -= int64(d)
	return d, err
}

func (r *countingBufferedReader) ReadString(delim byte) (string, error) {
	s, err := r.BufferedReader.ReadString(delim)
	r.remaining -= int64(len(s))
	return s, err
}

func (r *countingBufferedReader) ReadSlice(delim byte) ([]byte, error) {
	b, err := r.BufferedReader.ReadSlice(delim)
	r.remaining -= int64(len(b))
	return b, err
}

func (r *countingBufferedReader) ReadBytes(delim byte) ([]byte, error) {
	b, err := r.BufferedReader.ReadBytes(delim)
	r.remaining -= int64(len(b))
	return b, err
}

// isDrained discards the single trailing LF only if it is already buffered, so it never blocks on the pipe.
func (r *countingBufferedReader) isDrained() bool {
	if r.remaining == 1 && r.Buffered() > 0 {
		if peek, err := r.Peek(1); err == nil && len(peek) == 1 && peek[0] == '\n' {
			_, err = r.Discard(1)
			return err == nil && r.remaining == 0
		}
	}
	return r.remaining == 0
}

// catFileBatchCommand implements the CatFileBatch interface using the "cat-file --batch-command" command
// ref: https://git-scm.com/docs/git-cat-file#Documentation/git-cat-file.txt---batch-command
type catFileBatchCommand struct {
	ctx          context.Context
	repo         RepositoryFacade
	env          []string
	batch        *catFileBatchCommunicator
	pooled       bool
	tainted      bool
	dirInfo      os.FileInfo
	createdAt    time.Time
	checkoutGen  uint64
	cancelStop   func() bool
	activeReader *countingBufferedReader
}

func (b *catFileBatchCommand) getBatch(callerInfo string) *catFileBatchCommunicator {
	if b.batch != nil {
		return b.batch
	}
	if len(b.env) == 0 && isPoolableRepo(b.repo) {
		batch, dirInfo, createdAt, gen := globalCatFilePool.get(b.repo, callerInfo)
		b.batch = batch
		b.dirInfo = dirInfo
		b.createdAt = createdAt
		b.checkoutGen = gen
		b.pooled = true
		b.cancelStop = context.AfterFunc(b.ctx, func() {
			batch.Close()
		})
		return b.batch
	}
	b.batch = newCatFileBatch(b.ctx, b.repo, gitcmd.NewCommand("cat-file", "--batch-command").WithEnv(b.env).WithParentCallerInfo(callerInfo))
	return b.batch
}

func (b *catFileBatchCommand) checkActiveReader() {
	if b.activeReader != nil {
		if !b.activeReader.isDrained() {
			b.tainted = true
		}
		b.activeReader = nil
	}
}

func (b *catFileBatchCommand) Context() context.Context {
	return b.ctx
}

func (b *catFileBatchCommand) QueryContent(obj string) (*CatFileObject, BufferedReader, error) {
	if strings.Contains(obj, "\n") {
		setting.PanicInDevOrTesting("invalid object name with newline: %q", obj)
	}
	if err := b.ctx.Err(); err != nil {
		return nil, nil, err
	}
	b.checkActiveReader()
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
	rd := &countingBufferedReader{
		BufferedReader: batch.respReader,
		remaining:      info.Size + 1,
	}
	b.activeReader = rd
	return info, rd, nil
}

func (b *catFileBatchCommand) QueryInfo(obj string) (*CatFileObject, error) {
	if strings.Contains(obj, "\n") {
		setting.PanicInDevOrTesting("invalid object name with newline: %q", obj)
	}
	if err := b.ctx.Err(); err != nil {
		return nil, err
	}
	b.checkActiveReader()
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

func (b *catFileBatchCommand) closeWithPolicy(allowPool bool) {
	if b.batch == nil {
		return
	}
	canPool := allowPool && b.pooled && !b.tainted && b.ctx.Err() == nil
	if canPool {
		b.checkActiveReader()
		canPool = !b.tainted
	} else {
		b.activeReader = nil
	}
	if b.cancelStop != nil {
		if !b.cancelStop() {
			canPool = false
		}
		b.cancelStop = nil
	}
	if canPool {
		globalCatFilePool.put(b.repo, b.batch, b.dirInfo, b.createdAt, b.checkoutGen)
	} else {
		b.batch.Close()
	}
	b.batch = nil
	b.dirInfo = nil
	b.pooled = false
	b.tainted = false
}

func (b *catFileBatchCommand) Close() {
	b.closeWithPolicy(true)
}

func (b *catFileBatchCommand) discard() {
	b.closeWithPolicy(false)
}
