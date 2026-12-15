package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"

	"gosuda.org/webjjonku/internal/config"
	"gosuda.org/webjjonku/internal/loopguard"
)

// DecodeArgs decodes raw JSON arguments into target struct T with strict unknown field checks.
func DecodeArgs[T any](raw json.RawMessage) (T, error) {
	var v T
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) || bytes.Equal(trimmed, []byte("{}")) {
		return v, nil
	}
	dec := json.NewDecoder(bytes.NewReader(trimmed))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&v); err != nil {
		return v, fmt.Errorf("invalid arguments: %w", err)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return v, fmt.Errorf("invalid arguments: unexpected trailing data")
	}
	return v, nil
}

func getConfig(deps *Deps) *config.Config {
	if deps != nil && deps.Config != nil {
		if cfg := deps.Config(); cfg != nil {
			return cfg
		}
	}
	return config.Default()
}

func guardFor(deps *Deps, ctx context.Context) *loopguard.Guard {
	if deps == nil {
		return nil
	}
	if deps.GuardFor != nil {
		if g := deps.GuardFor(ctx); g != nil {
			return g
		}
	}
	return deps.Guard
}

func invalidateReadCache(deps *Deps, ctx context.Context, canonicalPath string) {
	if deps == nil || canonicalPath == "" {
		return
	}
	if deps.InvalidateReadCache != nil {
		deps.InvalidateReadCache(canonicalPath)
		return
	}
	if g := guardFor(deps, ctx); g != nil {
		g.InvalidatePath(canonicalPath)
	}
}
