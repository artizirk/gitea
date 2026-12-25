// Copyright 2025 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package attribute

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"
	"strings"

	"gitea.dev/modules/cache"
	"gitea.dev/modules/git"
	"gitea.dev/modules/git/gitcmd"
	"gitea.dev/modules/setting"
)

func checkAttrCommand(treeish string, filenames, attributes []string) *gitcmd.Command {
	cmd := gitcmd.NewCommand("check-attr", "-z")
	if len(attributes) == 0 {
		cmd.AddArguments("--all")
	}

	if treeish != "" {
		cmd.AddOptionValues("--source", treeish)
	} else {
		// Read from existing index, in cases where the repo is bare and has an index,
		// or the work tree contains unstaged changes that shouldn't affect the attribute check.
		// It is caller's responsibility to add changed ".gitattributes" into the index if they want to respect the new changes.
		cmd.AddArguments("--cached")
	}

	cmd.AddDynamicArguments(attributes...)
	if len(filenames) > 0 {
		cmd.AddDashesAndList(filenames...)
	}
	return cmd
}

type CheckAttributeOpts struct {
	Filenames  []string
	Attributes []string
}

// CheckAttributes return the attributes of the given filenames and attributes in the given treeish.
// If treeish is empty, then it will use current working directory, otherwise it will use the provided treeish on the bare repo
func CheckAttributes(ctx context.Context, gitRepo *git.Repository, treeish string, opts CheckAttributeOpts) (map[string]*Attributes, error) {
	runCheckAttr := func() ([]byte, error) {
		out, _, err := checkAttrCommand(treeish, opts.Filenames, opts.Attributes).
			WithEnv(append(os.Environ(), "GIT_FLUSH=1")).
			WithRepo(gitRepo).
			RunStdBytes(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to run check-attr: %w", err)
		}
		return out, nil
	}

	var stdout []byte
	var err error
	if cacheKey, ok := buildCheckAttrCacheKey(ctx, gitRepo, treeish, opts); ok {
		c := cache.GetCache()
		if cached, found := c.Get(cacheKey); found {
			stdout = []byte(cached)
		} else {
			stdout, err = runCheckAttr()
			if err != nil {
				return nil, err
			}
			// Best-effort cache write: never fail a successful check-attr on a cache backend error.
			_ = c.Put(cacheKey, string(stdout), setting.CacheService.TTLSeconds())
		}
	} else {
		stdout, err = runCheckAttr()
		if err != nil {
			return nil, err
		}
	}

	fields := bytes.Split(stdout, []byte{'\000'})
	if len(fields)%3 != 1 {
		return nil, errors.New("wrong number of fields in return from check-attr")
	}

	attributesMap := make(map[string]*Attributes)
	for i := 0; i < (len(fields) / 3); i++ {
		filename := string(fields[3*i])
		attribute := string(fields[3*i+1])
		info := string(fields[3*i+2])
		attribute2info, ok := attributesMap[filename]
		if !ok {
			attribute2info = NewAttributes()
			attributesMap[filename] = attribute2info
		}
		attribute2info.m[attribute] = Attribute(info)
	}

	return attributesMap, nil
}

func buildCheckAttrCacheKey(ctx context.Context, gitRepo *git.Repository, treeish string, opts CheckAttributeOpts) (string, bool) {
	if !gitRepo.IsManaged() || len(opts.Filenames) == 0 || len(opts.Filenames) > 8 || setting.CacheService.TTL <= 0 || cache.GetCache() == nil {
		return "", false
	}
	objFmt, err := gitRepo.GetObjectFormat(ctx)
	if err != nil || !isFullHexHash(treeish, objFmt.FullLength()) {
		return "", false
	}

	// Keep the SafeCacheKey prefix short for memcached's 250-byte key limit; put variable inputs in the hashed part.
	var sb strings.Builder
	sb.WriteString(treeish)
	sb.WriteByte(':')
	sb.WriteString(strconv.Itoa(len(opts.Attributes)))
	for _, a := range opts.Attributes {
		sb.WriteByte(':')
		sb.WriteString(strconv.Itoa(len(a)))
		sb.WriteByte('#')
		sb.WriteString(a)
	}
	sb.WriteByte(':')
	sb.WriteString(strconv.Itoa(len(opts.Filenames)))
	for _, f := range opts.Filenames {
		sb.WriteByte(':')
		sb.WriteString(strconv.Itoa(len(f)))
		sb.WriteByte('#')
		sb.WriteString(f)
	}
	return cache.SafeCacheKey("git-check-attr:"+gitRepo.GitRepoManagedID(), sb.String()), true
}

func isFullHexHash(s string, expectedLen int) bool {
	if len(s) != expectedLen {
		return false
	}
	for i := range len(s) {
		c := s[i]
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
