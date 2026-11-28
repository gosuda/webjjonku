package tools

import (
	"fmt"
	"regexp"
	"strings"
)

// All returns all 32 native tools in deterministic fixed order across Categories A through H.
func All(deps *Deps) []ToolDef {
	tools := make([]ToolDef, 0, 32)
	tools = append(tools, RegisterWorkspaceTools(deps)...) // 1-5
	tools = append(tools, RegisterFSTools(deps)...)        // 6-13
	tools = append(tools, RegisterLSPTool(deps)...)        // 14
	tools = append(tools, RegisterExecTools(deps)...)      // 15-16
	tools = append(tools, RegisterGitTools(deps)...)       // 17-21
	tools = append(tools, RegisterMemoryTools(deps)...)    // 22-27
	tools = append(tools, RegisterSkillsTools(deps)...)    // 28-29
	tools = append(tools, RegisterMediaTools(deps)...)     // 30-32
	return tools
}

var toolNameRegex = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// ValidateToolDef verifies wire contract invariants for a native tool definition.
func ValidateToolDef(def ToolDef) error {
	if !toolNameRegex.MatchString(def.Name) {
		return fmt.Errorf("invalid tool name %q: must match ^[a-z0-9_]{1,64}$", def.Name)
	}
	if strings.TrimSpace(def.Title) == "" {
		return fmt.Errorf("tool %q title must be non-empty", def.Name)
	}
	if strings.TrimSpace(def.Description) == "" {
		return fmt.Errorf("tool %q description must be non-empty", def.Name)
	}
	if len(def.Description) > 1536 {
		return fmt.Errorf("tool %q description exceeds 1536 UTF-8 bytes (%d)", def.Name, len(def.Description))
	}
	if strings.ContainsRune(def.Description, '\u2014') || strings.ContainsRune(def.Title, '\u2014') {
		return fmt.Errorf("tool %q contains prohibited em-dash character", def.Name)
	}
	if def.InputSchema == nil {
		return fmt.Errorf("tool %q inputSchema must not be nil", def.Name)
	}
	if err := validateSchemaObject(def.Name, "$", def.InputSchema); err != nil {
		return err
	}
	return nil
}

func validateSchemaObject(toolName, path string, schema map[string]any) error {
	if _, hasOneOf := schema["oneOf"]; hasOneOf {
		return fmt.Errorf("tool %q schema at %s must not use oneOf", toolName, path)
	}
	if _, hasAnyOf := schema["anyOf"]; hasAnyOf {
		return fmt.Errorf("tool %q schema at %s must not use anyOf", toolName, path)
	}

	if typ, _ := schema["type"].(string); typ == "object" {
		ap, ok := schema["additionalProperties"].(bool)
		if !ok || ap {
			return fmt.Errorf("tool %q schema at %s must set additionalProperties: false", toolName, path)
		}
	}

	if props, ok := schema["properties"].(map[string]any); ok {
		for k, raw := range props {
			if sub, ok := raw.(map[string]any); ok {
				if err := validateSchemaObject(toolName, path+"."+k, sub); err != nil {
					return err
				}
			}
		}
	}
	if items, ok := schema["items"].(map[string]any); ok {
		if err := validateSchemaObject(toolName, path+"[]", items); err != nil {
			return err
		}
	}
	return nil
}
