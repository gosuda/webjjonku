package hashline

import (
	"fmt"
	"maps"
	"slices"
)

// Clipboard stores anonymous and named (@register) cut buffers with
// transactional fork/commit semantics.
type Clipboard struct {
	anon            []string
	hasAnon         bool
	pendingAnonCuts int
	named           map[string][]string
}

// NewClipboard constructs an empty Clipboard.
func NewClipboard() *Clipboard {
	return &Clipboard{
		named: make(map[string][]string),
	}
}

// StartBatch creates a batch-scoped working clipboard that inherits persisted
// named registers while clearing any anonymous cut buffer.
func (c *Clipboard) StartBatch() *Clipboard {
	next := &Clipboard{
		named: make(map[string][]string, len(c.named)),
	}
	for k, v := range c.named {
		next.named[k] = slices.Clone(v)
	}
	return next
}

// Fork creates a deep copy of the clipboard for speculative execution
// (such as Myers stale-tag recovery or multi-section staging).
func (c *Clipboard) Fork() *Clipboard {
	cp := &Clipboard{
		hasAnon:         c.hasAnon,
		pendingAnonCuts: c.pendingAnonCuts,
		named:           make(map[string][]string, len(c.named)),
	}
	if c.hasAnon {
		cp.anon = slices.Clone(c.anon)
	}
	for k, v := range c.named {
		cp.named[k] = slices.Clone(v)
	}
	return cp
}

// CommitFrom commits persisted named registers from src into c after disk
// writes succeed.
func (c *Clipboard) CommitFrom(src *Clipboard) {
	if src == nil {
		return
	}
	if c.named == nil {
		c.named = make(map[string][]string, len(src.named))
	}
	clear(c.named)
	for k, v := range src.named {
		c.named[k] = slices.Clone(v)
	}
}

// Cut stores captured lines into a named register or the anonymous buffer.
func (c *Clipboard) Cut(register string, lines []string) {
	cp := slices.Clone(lines)
	if register != "" {
		if c.named == nil {
			c.named = make(map[string][]string)
		}
		c.named[register] = cp
		return
	}
	c.anon = cp
	c.hasAnon = true
	c.pendingAnonCuts++
}

// Paste retrieves lines from a named register or consumes the anonymous buffer.
// An anonymous paste fails if no anonymous cut exists or if more than one
// unconsumed anonymous cut occurred before pasting.
func (c *Clipboard) Paste(register string) ([]string, error) {
	if register != "" {
		lines, ok := c.named[register]
		if !ok {
			return nil, fmt.Errorf("clipboard register @%s is empty", register)
		}
		return slices.Clone(lines), nil
	}
	if !c.hasAnon {
		return nil, fmt.Errorf("no anonymous cut available to paste")
	}
	if c.pendingAnonCuts > 1 {
		return nil, fmt.Errorf("ambiguous anonymous paste: %d unconsumed anonymous cuts; use named @registers", c.pendingAnonCuts)
	}
	c.pendingAnonCuts = 0
	return slices.Clone(c.anon), nil
}

// NamedRegisters returns a snapshot of the currently stored named registers.
func (c *Clipboard) NamedRegisters() map[string][]string {
	out := make(map[string][]string, len(c.named))
	maps.Copy(out, c.named)
	for k, v := range out {
		out[k] = slices.Clone(v)
	}
	return out
}
