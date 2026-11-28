package search

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"gosuda.org/webjjonku/internal/hashline"
	"gosuda.org/webjjonku/internal/loopguard"
	"gosuda.org/webjjonku/internal/workspace"
)

func TestBatchReadFairQuotaAndNoFalseReadCacheOnTruncatedItem(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()

	// Create 1 large file (~8 KiB) and 3 small files (~100 B each).
	var big strings.Builder
	for i := 1; i <= 200; i++ {
		fmt.Fprintf(&big, "line %03d: %s\n", i, strings.Repeat("x", 32))
	}
	files := map[string]string{
		"big.txt":   big.String(),
		"small1.go": "package s1\nfunc One() int { return 1 }\n",
		"small2.go": "package s2\nfunc Two() int { return 2 }\n",
		"small3.go": "package s3\nfunc Three() int { return 3 }\n",
	}
	for name, content := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(content), 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}

	ws, err := workspace.NewManager([]string{dir}, dir)
	if err != nil {
		t.Fatalf("NewManager: %v", err)
	}
	defer func() { _ = ws.Close() }()

	edits := hashline.NewEditStore()
	guard := loopguard.NewGuard()
	// Tight 2048-byte batch budget: big.txt must be truncated, while all 3 small files fit completely.
	eng := NewEngine(ws, edits, nil, guard, WithDefaultBatchBytes(2048))

	res, err := eng.BatchRead(context.Background(), BatchReadRequest{
		Requests: []BatchItem{
			{Kind: "read", Read: &ReadRequest{Path: "big.txt"}},
			{Kind: "read", Read: &ReadRequest{Path: "small1.go"}},
			{Kind: "read", Read: &ReadRequest{Path: "small2.go"}},
			{Kind: "read", Read: &ReadRequest{Path: "small3.go"}},
		},
	})
	if err != nil {
		t.Fatalf("BatchRead failed: %v", err)
	}

	// 1. Small trailing files MUST NOT be starved by leading big.txt.
	for _, want := range []string{"func One()", "func Two()", "func Three()"} {
		if !strings.Contains(res.Output, want) {
			t.Fatalf("trailing small file starved in BatchRead output:\n%s", res.Output)
		}
	}
	if !res.Items[0].Truncated {
		t.Fatalf("expected big.txt to be marked Truncated=true")
	}

	// 2. Truncated big.txt MUST NOT be cached in readCache (next read_file must return real content, not stub).
	followBig, err := eng.ReadFile(context.Background(), ReadRequest{Path: "big.txt"})
	if err != nil {
		t.Fatalf("ReadFile(big.txt) failed: %v", err)
	}
	if followBig.FromCache || strings.Contains(followBig.Output, "Unchanged since earlier read") {
		t.Fatalf("truncated batch_read item poisoned readCache: %s", followBig.Output)
	}

	// 3. Fully delivered small1.go SHOULD be cached in readCache.
	followSmall, err := eng.ReadFile(context.Background(), ReadRequest{Path: "small1.go"})
	if err != nil {
		t.Fatalf("ReadFile(small1.go) failed: %v", err)
	}
	if !followSmall.FromCache {
		t.Fatalf("expected fully delivered small1.go to hit readCache")
	}
}
