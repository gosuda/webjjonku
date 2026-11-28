package search

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"golang.org/x/sync/errgroup"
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
}

// BatchReadResult aggregates all ordered sub-request results and the
// concatenated labeled output string.
type BatchReadResult struct {
	Output string
	Items  []BatchItemResult
}

// BatchRead executes up to 16 read/grep/glob sub-requests concurrently using
// errgroup, deduplicating identical sub-requests so each unique request runs
// once, and returns labeled sections concatenated in exact original order.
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

	// Validate all sub-requests and build deduplication keys before launching goroutines.
	type uniqueWork struct {
		key       string
		firstIdx  int
		item      BatchItem
		label     string
		output    string
		errString string
	}

	keys := make([]string, n)
	labels := make([]string, n)
	workByKey := make(map[string]*uniqueWork, n)
	uniqueList := make([]*uniqueWork, 0, n)

	for i, item := range req.Requests {
		label, err := validateBatchItem(i, item)
		if err != nil {
			return BatchReadResult{}, err
		}
		key := batchItemDedupKey(item)
		keys[i] = key
		labels[i] = label
		if _, exists := workByKey[key]; !exists {
			w := &uniqueWork{
				key:      key,
				firstIdx: i,
				item:     item,
				label:    label,
			}
			workByKey[key] = w
			uniqueList = append(uniqueList, w)
		}
	}

	g, gctx := errgroup.WithContext(ctx)
	for _, work := range uniqueList {
		w := work
		g.Go(func() error {
			if err := gctx.Err(); err != nil {
				return err
			}
			out, err := e.executeBatchItem(gctx, w.item)
			if err != nil {
				if gctx.Err() != nil {
					return gctx.Err()
				}
				w.errString = err.Error()
				return nil
			}
			w.output = out
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return BatchReadResult{}, err
	}

	items := make([]BatchItemResult, n)
	var b strings.Builder

	for i := 0; i < n; i++ {
		w := workByKey[keys[i]]
		isDup := w.firstIdx != i
		itemRes := BatchItemResult{
			Index:        i,
			Kind:         req.Requests[i].Kind,
			Label:        labels[i],
			Output:       w.output,
			Error:        w.errString,
			Deduplicated: isDup,
		}
		if isDup {
			itemRes.DuplicateOf = w.firstIdx + 1
		}
		items[i] = itemRes

		if i > 0 {
			b.WriteString("\n\n")
		}
		if isDup {
			fmt.Fprintf(&b, "=== [%d/%d] %s (duplicate of #%d) ===\n[See section #%d above]",
				i+1, n, labels[i], w.firstIdx+1, w.firstIdx+1)
			continue
		}
		fmt.Fprintf(&b, "=== [%d/%d] %s ===", i+1, n, labels[i])
		if w.errString != "" {
			fmt.Fprintf(&b, "\n[Error: %s]", w.errString)
		} else if w.output != "" {
			b.WriteByte('\n')
			b.WriteString(w.output)
		}
	}

	return BatchReadResult{
		Output: b.String(),
		Items:  items,
	}, nil
}

func (e *Engine) executeBatchItem(ctx context.Context, item BatchItem) (string, error) {
	switch item.Kind {
	case "read":
		res, err := e.ReadFile(ctx, *item.Read)
		if err != nil {
			return "", err
		}
		return res.Output, nil
	case "grep":
		res, err := e.Grep(ctx, *item.Grep)
		if err != nil {
			return "", err
		}
		return res.Output, nil
	case "glob":
		res, err := e.Glob(ctx, *item.Glob)
		if err != nil {
			return "", err
		}
		return res.Output, nil
	default:
		return "", fmt.Errorf("unsupported batch item kind %q", item.Kind)
	}
}

func validateBatchItem(idx int, item BatchItem) (string, error) {
	switch item.Kind {
	case "read":
		if item.Read == nil {
			return "", fmt.Errorf("batch item %d: kind=read requires read request", idx)
		}
		return fmt.Sprintf("read: %s", item.Read.Path), nil
	case "grep":
		if item.Grep == nil {
			return "", fmt.Errorf("batch item %d: kind=grep requires grep request", idx)
		}
		label := fmt.Sprintf("grep: %q", item.Grep.Pattern)
		if item.Grep.Path != "" {
			label += " in " + item.Grep.Path
		}
		return label, nil
	case "glob":
		if item.Glob == nil {
			return "", fmt.Errorf("batch item %d: kind=glob requires glob request", idx)
		}
		label := fmt.Sprintf("glob: %s", item.Glob.Pattern)
		if item.Glob.Path != "" {
			label += " in " + item.Glob.Path
		}
		return label, nil
	default:
		return "", fmt.Errorf("batch item %d: unsupported kind %q (expected read, grep, or glob)", idx, item.Kind)
	}
}

func batchItemDedupKey(item BatchItem) string {
	b, err := json.Marshal(item)
	if err != nil {
		return fmt.Sprintf("%+v", item)
	}
	return string(b)
}
