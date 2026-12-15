package search

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"golang.org/x/sync/errgroup"
)

const (
	batchSectionOverheadBytes = 96
	minBatchItemQuotaBytes    = 512
)

// BatchItem describes a single sub-request inside BatchReadRequest.
// Kind must be one of "read", "grep", or "glob".
type BatchItem struct {
	Kind string       `json:"kind"`
	Read *ReadRequest `json:"read,omitempty"`
	Grep *GrepRequest `json:"grep,omitempty"`
	Glob *GlobRequest `json:"glob,omitempty"`
}

// BatchReadRequest contains up to MaxBatchRequests (16) sub-requests to execute
// concurrently in a single turn.
type BatchReadRequest struct {
	Requests []BatchItem `json:"requests"`
	MaxBytes int         `json:"max_bytes,omitempty"`
}

// BatchItemResult captures the outcome of a single BatchRead sub-request.
type BatchItemResult struct {
	Index        int
	Kind         string
	Label        string
	Output       string
	Error        string
	Deduplicated bool
	DuplicateOf  int // 1-based section index when Deduplicated is true
	Truncated    bool
	ReadMeta     *ReadResult
	GrepMeta     *GrepResult
	GlobMeta     *GlobResult
}

// BatchReadResult aggregates all ordered sub-request results and the
// concatenated labeled output string.
type BatchReadResult struct {
	Output string
	Items  []BatchItemResult
}

type batchWork struct {
	firstIdx    int
	item        BatchItem
	label       string
	output      string
	errString   string
	truncated   bool
	commitFn    func(allowReadCache bool)
	readMeta    *ReadResult
	grepMeta    *GrepResult
	pendingGrep *grepRendering
	globMeta    *GlobResult
}

// BatchRead executes up to 16 read/grep/glob sub-requests concurrently using
// errgroup, deduplicating identical sub-requests, allocating a fair water-filling
// byte quota across items, and committing readCache / EditStore provenance ONLY
// for delivered output (truncated reads never populate duplicate-read cache).
func (e *Engine) BatchRead(ctx context.Context, req BatchReadRequest) (BatchReadResult, error) {
	if err := ctx.Err(); err != nil {
		return BatchReadResult{}, err
	}
	n := len(req.Requests)
	if n == 0 {
		return BatchReadResult{}, ErrEmptyBatch
	}
	if n > MaxBatchRequests {
		return BatchReadResult{}, fmt.Errorf("%w (got %d)", ErrBatchTooLarge, n)
	}
	totalBudget := batchBudget(e, req)
	ordered, uniqueList, err := dedupBatchRequests(req.Requests)
	if err != nil {
		return BatchReadResult{}, err
	}
	if err := e.runBatchWork(ctx, uniqueList, totalBudget); err != nil {
		return BatchReadResult{}, err
	}
	e.applyBatchQuotas(ctx, uniqueList, totalBudget)
	return buildBatchResult(req, ordered), nil
}

func batchBudget(e *Engine, req BatchReadRequest) int {
	totalBudget := req.MaxBytes
	if totalBudget <= 0 {
		totalBudget = e.defaultBatchBytes
	}
	if totalBudget <= 0 {
		totalBudget = DefaultBatchMaxBytes
	}
	return totalBudget
}

func dedupBatchRequests(requests []BatchItem) ([]*batchWork, []*batchWork, error) {
	n := len(requests)
	ordered := make([]*batchWork, n)
	workByKey := make(map[any]*batchWork, n)
	uniqueList := make([]*batchWork, 0, n)
	for i, item := range requests {
		key, label, err := validateBatchItem(i, item)
		if err != nil {
			return nil, nil, err
		}
		w := workByKey[key]
		if w == nil {
			w = &batchWork{firstIdx: i, item: item, label: label}
			workByKey[key] = w
			uniqueList = append(uniqueList, w)
		}
		ordered[i] = w
	}
	return ordered, uniqueList, nil
}

func (e *Engine) runBatchWork(ctx context.Context, uniqueList []*batchWork, totalBudget int) error {
	g, gctx := errgroup.WithContext(ctx)
	for _, w := range uniqueList {
		g.Go(func() error {
			return e.execBatchWork(gctx, w, totalBudget)
		})
	}
	return g.Wait()
}

func (e *Engine) execBatchWork(gctx context.Context, w *batchWork, totalBudget int) error {
	if err := gctx.Err(); err != nil {
		return err
	}
	execRes, err := e.executeBatchItem(gctx, w.item, totalBudget)
	if err != nil {
		if gctx.Err() != nil {
			return gctx.Err()
		}
		w.errString = err.Error()
		return nil
	}
	w.output = execRes.output
	w.truncated = execRes.truncated
	w.commitFn = execRes.commitFn
	w.readMeta = execRes.readMeta
	w.pendingGrep = execRes.pendingGrep
	w.globMeta = execRes.globMeta
	return nil
}

func (e *Engine) applyBatchQuotas(ctx context.Context, uniqueList []*batchWork, totalBudget int) {
	// Compute fair water-filling per-item quotas so small items leave unused
	// budget for larger items while no early large item starves later items.
	bodyBudget := totalBudget - len(uniqueList)*batchSectionOverheadBytes
	if bodyBudget < len(uniqueList)*minBatchItemQuotaBytes && totalBudget > 0 {
		bodyBudget = totalBudget
	}
	quotas := computeFairBatchQuotas(uniqueList, bodyBudget, batchWorkSize)
	// Enforce quotas and commit readCache / EditStore ONLY for actually delivered output.
	for i, w := range uniqueList {
		e.applyWorkQuota(ctx, w, quotas[i])
	}
}

func batchWorkSize(w *batchWork) int {
	if w.errString != "" {
		return len(w.errString)
	}
	return len(w.output)
}

func (e *Engine) applyWorkQuota(ctx context.Context, w *batchWork, quota int) {
	if w.errString != "" {
		return
	}
	cut := len(w.output)
	if cut > quota {
		if w.item.Kind == "read" && w.item.Read != nil && e.rereadBatchWork(ctx, w, quota) {
			return
		}
		w.output, cut = truncateBatchOutput(w.output, quota)
		w.truncated = true
	} else if w.commitFn != nil {
		w.commitFn(!w.truncated)
	}
	if w.pendingGrep != nil {
		meta := w.pendingGrep.deliver(ctx, cut)
		meta.Output = ""
		w.grepMeta = &meta
		w.pendingGrep = nil
	}
}

func (e *Engine) rereadBatchWork(ctx context.Context, w *batchWork, quota int) bool {
	if quota < 64 {
		w.output = "[Omitted due to batch_read budget; call read_file directly for this file]"
		w.truncated = true
		w.commitFn = nil
		return true
	}
	subReq := *w.item.Read
	subReq.MaxBytes = quota
	subReq.DeferCommit = true
	reRes, rErr := e.ReadFile(ctx, subReq)
	if rErr != nil {
		return false
	}
	w.output = reRes.Output
	w.truncated = true
	if reRes.Commit != nil {
		// Record seen lines for delivered portion only; NEVER populate readCache.
		reRes.Commit(false)
	}
	return true
}

func buildBatchResult(req BatchReadRequest, ordered []*batchWork) BatchReadResult {
	n := len(req.Requests)
	items := make([]BatchItemResult, n)
	var b strings.Builder
	for i, w := range ordered {
		items[i] = batchItemResult(req, w, i)
		writeBatchSection(&b, w, n, i)
	}
	return BatchReadResult{Output: b.String(), Items: items}
}

func batchItemResult(req BatchReadRequest, w *batchWork, i int) BatchItemResult {
	isDup := w.firstIdx != i
	itemRes := BatchItemResult{
		Index:        i,
		Kind:         req.Requests[i].Kind,
		Label:        w.label,
		Output:       w.output,
		Error:        w.errString,
		Deduplicated: isDup,
		Truncated:    w.truncated,
		ReadMeta:     w.readMeta,
		GrepMeta:     w.grepMeta,
		GlobMeta:     w.globMeta,
	}
	if isDup {
		itemRes.DuplicateOf = w.firstIdx + 1
	}
	return itemRes
}

func writeBatchSection(b *strings.Builder, w *batchWork, n, i int) {
	if i > 0 {
		b.WriteString("\n\n")
	}
	if w.firstIdx != i {
		fmt.Fprintf(b, "=== [%d/%d] %s (duplicate of #%d) ===\n[See section #%d above]",
			i+1, n, w.label, w.firstIdx+1, w.firstIdx+1)
		return
	}
	fmt.Fprintf(b, "=== [%d/%d] %s ===", i+1, n, w.label)
	if w.errString != "" {
		fmt.Fprintf(b, "\n[Error: %s]", w.errString)
	} else if w.output != "" {
		b.WriteByte('\n')
		b.WriteString(w.output)
	}
}

// computeFairBatchQuotas distributes totalBudget across items using water-filling:
// items smaller than the current fair share keep their full size and redistribute
// unused bytes evenly among remaining larger items.
func computeFairBatchQuotas[T any](items []T, totalBudget int, sizeOf func(T) int) []int {
	n := len(items)
	quotas := make([]int, n)
	if n == 0 || totalBudget <= 0 {
		return quotas
	}

	type indexed struct {
		idx  int
		size int
	}
	order := make([]indexed, n)
	totalNeeded := 0
	for i, it := range items {
		sz := sizeOf(it)
		order[i] = indexed{idx: i, size: sz}
		totalNeeded += sz
	}
	if totalNeeded <= totalBudget {
		for _, o := range order {
			quotas[o.idx] = o.size
		}
		return quotas
	}

	sort.Slice(order, func(i, j int) bool {
		if order[i].size != order[j].size {
			return order[i].size < order[j].size
		}
		return order[i].idx < order[j].idx
	})

	remainingBudget := totalBudget
	for pos, o := range order {
		remainingItems := n - pos
		fairShare := remainingBudget / remainingItems
		if o.size <= fairShare {
			quotas[o.idx] = o.size
			remainingBudget -= o.size
		} else {
			quotas[o.idx] = fairShare
			remainingBudget -= fairShare
		}
	}
	return quotas
}

func truncateBatchOutput(out string, maxBytes int) (string, int) {
	const notice = "\n[Truncated by batch_read budget; re-run targeted read/grep/glob directly]"
	if maxBytes <= len(notice) {
		return strings.TrimPrefix(notice, "\n"), 0
	}
	limit := maxBytes - len(notice)
	cut := floorUTF8Bytes(out, limit)
	if nl := strings.LastIndexByte(out[:cut], '\n'); nl > 0 {
		cut = nl
	}
	return out[:cut] + notice, cut
}

type batchExecOutcome struct {
	output      string
	truncated   bool
	commitFn    func(bool)
	readMeta    *ReadResult
	pendingGrep *grepRendering
	globMeta    *GlobResult
}

func (e *Engine) executeBatchItem(ctx context.Context, item BatchItem, maxBytes int) (batchExecOutcome, error) {
	switch item.Kind {
	case "read":
		subReq := *item.Read
		subReq.DeferCommit = true
		if subReq.MaxBytes <= 0 || subReq.MaxBytes > maxBytes {
			subReq.MaxBytes = maxBytes
		}
		res, err := e.ReadFile(ctx, subReq)
		if err != nil {
			return batchExecOutcome{}, err
		}
		metaCopy := res
		metaCopy.Commit = nil
		metaCopy.Output = ""
		return batchExecOutcome{
			output:    res.Output,
			truncated: res.Truncated,
			commitFn:  res.Commit,
			readMeta:  &metaCopy,
		}, nil
	case "grep":
		return e.executeBatchGrep(ctx, *item.Grep, maxBytes)
	case "glob":
		res, err := e.Glob(ctx, *item.Glob)
		if err != nil {
			return batchExecOutcome{}, err
		}
		metaCopy := res
		metaCopy.Output = ""
		return batchExecOutcome{
			output:   res.Output,
			globMeta: &metaCopy,
		}, nil
	default:
		return batchExecOutcome{}, fmt.Errorf("unsupported batch item kind %q", item.Kind)
	}
}

func (e *Engine) executeBatchGrep(ctx context.Context, req GrepRequest, maxBytes int) (batchExecOutcome, error) {
	if req.MaxBytes <= 0 || req.MaxBytes > maxBytes {
		req.MaxBytes = maxBytes
	}
	page, err := e.selectGrepPage(ctx, req)
	if err != nil {
		return batchExecOutcome{}, err
	}
	var rendered grepRendering
	if req.FilesOnly {
		rendered = page.renderFilesOnly()
	} else {
		rendered = e.renderGrep(page.files, page.maxBytes, page.meta)
	}
	return batchExecOutcome{
		output:      rendered.output,
		truncated:   rendered.meta.Truncated,
		pendingGrep: &rendered,
	}, nil
}

func validateBatchItem(idx int, item BatchItem) (any, string, error) {
	switch item.Kind {
	case "read":
		if item.Read == nil {
			return nil, "", fmt.Errorf("batch item %d: kind=read requires read request", idx)
		}
		req := *item.Read
		req.DeferCommit = true
		return req, "read: " + req.Path, nil
	case "grep":
		if item.Grep == nil {
			return nil, "", fmt.Errorf("batch item %d: kind=grep requires grep request", idx)
		}
		label := fmt.Sprintf("grep: %q", item.Grep.Pattern)
		if item.Grep.Path != "" {
			label += " in " + item.Grep.Path
		}
		return *item.Grep, label, nil
	case "glob":
		if item.Glob == nil {
			return nil, "", fmt.Errorf("batch item %d: kind=glob requires glob request", idx)
		}
		label := "glob: " + item.Glob.Pattern
		if item.Glob.Path != "" {
			label += " in " + item.Glob.Path
		}
		return *item.Glob, label, nil
	default:
		return nil, "", fmt.Errorf("batch item %d: unsupported kind %q (expected read, grep, or glob)", idx, item.Kind)
	}
}
