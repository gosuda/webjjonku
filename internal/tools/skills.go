package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"gosuda.org/webjjonku/internal/chatctx"
	"gosuda.org/webjjonku/internal/skills"
)

// RegisterSkillsTools registers Category G tools (28-29): skills_list, skills_read.
func RegisterSkillsTools(deps *Deps) []ToolDef {
	return []ToolDef{
		{
			Name:        "skills_list",
			Title:       "List Skills",
			Description: "Discovers and lists all available skills (Repo, User, Built-in) with scope, description, policy, and warnings.",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type":                 "object",
				"properties":           map[string]any{},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				if _, err := DecodeArgs[struct{}](rawArgs); err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if deps == nil || deps.Skills == nil {
					return ToolOutcome{IsError: true, Text: "skills registry not initialized"}
				}

				var root string
				if deps.Workspace != nil {
					root = deps.Workspace.ActiveRootFor(chatctx.FromContext(ctx))
				}
				cat, err := deps.Skills.List(root)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}

				return ToolOutcome{Text: skills.FormatCatalog(cat)}
			},
		},
		{
			Name:        "skills_read",
			Title:       "Read Skill",
			Description: "Reads SKILL.md or a bundled resource file strictly confined inside a skill directory or embedded bundle.",
			ReadOnly:    true,
			Idempotent:  true,
			InputSchema: map[string]any{
				"type": "object",
				"properties": map[string]any{
					"name":     map[string]any{"type": "string", "minLength": 1},
					"resource": map[string]any{"type": "string"},
					"offset":   map[string]any{"type": "integer", "minimum": 0},
					"limit":    map[string]any{"type": "integer", "minimum": 1},
				},
				"required":             []string{"name"},
				"additionalProperties": false,
			},
			Handler: func(ctx context.Context, rawArgs json.RawMessage) ToolOutcome {
				args, err := DecodeArgs[struct {
					Name     string `json:"name"`
					Resource string `json:"resource"`
					Offset   int    `json:"offset"`
					Limit    int    `json:"limit"`
				}](rawArgs)
				if err != nil {
					return ToolOutcome{IsError: true, Text: err.Error()}
				}
				if strings.TrimSpace(args.Name) == "" {
					return ToolOutcome{IsError: true, Text: "skill name is required"}
				}
				if deps == nil || deps.Skills == nil {
					return ToolOutcome{IsError: true, Text: "skills registry not initialized"}
				}

				resource := args.Resource
				if resource == "" {
					resource = skills.SkillFilename
				}

				var root string
				if deps.Workspace != nil {
					root = deps.Workspace.ActiveRootFor(chatctx.FromContext(ctx))
				}
				readRes, err := deps.Skills.Read(root, args.Name, resource, args.Offset, args.Limit)
				if err != nil {
					if errors.Is(err, skills.ErrSkillNotFound) {
						cat, listErr := deps.Skills.List(root)
						if listErr == nil && cat != nil {
							names := cat.Names()
							if len(names) > 0 {
								return ToolOutcome{
									IsError: true,
									Text:    fmt.Sprintf("skill %q not found; available skills: %s", args.Name, strings.Join(names, ", ")),
								}
							}
						}
						return ToolOutcome{
							IsError: true,
							Text:    fmt.Sprintf("skill %q not found (no skills available)", args.Name),
						}
					}
					return ToolOutcome{IsError: true, Text: err.Error()}
				}

				return ToolOutcome{Text: skills.FormatReadResult(readRes)}
			},
		},
	}
}
