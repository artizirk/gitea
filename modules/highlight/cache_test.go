// Copyright 2026 The Gitea Authors. All rights reserved.
// SPDX-License-Identifier: MIT

package highlight

import (
	"html/template"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestHighlightLRUCache(t *testing.T) {
	code := "package main\nfunc main() {}\n"
	lines1, name1 := RenderFullFile("main.go", "", []byte(code))
	lines2, name2 := RenderFullFile("main.go", "", []byte(code))
	assert.Equal(t, name1, name2)
	assert.Equal(t, lines1, lines2)

	// Small budget cache evicts oldest entries cleanly.
	c := newHighlightLRUCache(320)
	k1 := makeHighlightCacheKey("a.go", "", "a")
	k2 := makeHighlightCacheKey("b.go", "", "b")
	c.put(k1, "<span>a</span>", nil, "Go")
	c.put(k2, "<span>b</span>", nil, "Go")
	_, _, _, ok1 := c.get(k1)
	_, _, _, ok2 := c.get(k2)
	assert.True(t, ok2)
	assert.False(t, ok1)

	// Mutating the caller's []byte after RenderFullFile must not corrupt the cached fallback string.
	buf := []byte("hello world\n")
	_, _ = RenderFullFile("plain.unknownext", "", buf)
	copy(buf, "HACKEDworld\n")
	linesB, _ := RenderFullFile("plain.unknownext", "", []byte("hello world\n"))
	assert.Equal(t, []template.HTML{"hello world\n"}, linesB)
}
