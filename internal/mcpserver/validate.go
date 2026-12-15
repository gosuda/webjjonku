package mcpserver

import (
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

const (
	maxToolDescriptionBytes = 1536
	forbiddenEmDash         = "\u2014"
)

var toolNameRegex = regexp.MustCompile(`^[a-z0-9_]{1,64}$`)

// ValidateToolRegistry verifies startup wire-contract invariants for every
// registered MCP tool definition.
func ValidateToolRegistry(tools []*mcp.Tool) error {
	if len(tools) == 0 {
		return fmt.Errorf("tool registry cannot be empty")
	}
	seenNames := make(map[string]struct{}, len(tools))
	for _, t := range tools {
		if err := checkTool(t, seenNames); err != nil {
			return err
		}
	}
	return nil
}

func checkTool(t *mcp.Tool, seenNames map[string]struct{}) error {
	if t == nil {
		return fmt.Errorf("tool cannot be nil")
	}
	if !toolNameRegex.MatchString(t.Name) {
		return fmt.Errorf("invalid tool name %q: must match ^[a-z0-9_]{1,64}$", t.Name)
	}
	if _, dup := seenNames[t.Name]; dup {
		return fmt.Errorf("duplicate tool name %q", t.Name)
	}
	seenNames[t.Name] = struct{}{}
	if err := checkToolText(t); err != nil {
		return err
	}
	rawMap, err := toolWireMap(t)
	if err != nil {
		return err
	}
	if err := checkToolInput(t, rawMap); err != nil {
		return err
	}
	return checkToolAnnotations(t, rawMap)
}

func checkToolText(t *mcp.Tool) error {
	if strings.TrimSpace(t.Description) == "" {
		return fmt.Errorf("tool %q description cannot be empty", t.Name)
	}
	if len(t.Description) > maxToolDescriptionBytes {
		return fmt.Errorf("tool %q description exceeds %d UTF-8 bytes (%d)", t.Name, maxToolDescriptionBytes, len(t.Description))
	}
	if strings.Contains(t.Description, forbiddenEmDash) {
		return fmt.Errorf("tool %q description contains forbidden em-dash", t.Name)
	}
	if strings.Contains(t.Title, forbiddenEmDash) {
		return fmt.Errorf("tool %q title contains forbidden em-dash", t.Name)
	}
	if t.Annotations != nil && strings.Contains(t.Annotations.Title, forbiddenEmDash) {
		return fmt.Errorf("tool %q annotation title contains forbidden em-dash", t.Name)
	}
	return nil
}

func toolWireMap(t *mcp.Tool) (map[string]any, error) {
	// Marshal and unmarshal to inspect the exact wire JSON representation.
	rawBytes, err := json.Marshal(t)
	if err != nil {
		return nil, fmt.Errorf("failed to marshal tool %q: %w", t.Name, err)
	}
	var rawMap map[string]any
	if err := json.Unmarshal(rawBytes, &rawMap); err != nil {
		return nil, fmt.Errorf("failed to unmarshal tool %q wire JSON: %w", t.Name, err)
	}
	return rawMap, nil
}

func checkToolInput(t *mcp.Tool, rawMap map[string]any) error {
	inputSchema, ok := rawMap["inputSchema"].(map[string]any)
	if !ok {
		return fmt.Errorf("tool %q inputSchema must be a JSON object", t.Name)
	}
	if typ, _ := inputSchema["type"].(string); typ != "object" {
		return fmt.Errorf("tool %q inputSchema type must be 'object', got %q", t.Name, typ)
	}
	addPropVal, exists := inputSchema["additionalProperties"]
	if !exists {
		return fmt.Errorf("tool %q inputSchema must explicitly set additionalProperties: false", t.Name)
	}
	addProp, ok := addPropVal.(bool)
	if !ok || addProp {
		return fmt.Errorf("tool %q inputSchema must have additionalProperties: false, got %v", t.Name, addPropVal)
	}
	if hasOneOfOrAnyOf(inputSchema) {
		return fmt.Errorf("tool %q inputSchema contains forbidden oneOf or anyOf keys", t.Name)
	}
	return nil
}

func checkToolAnnotations(t *mcp.Tool, rawMap map[string]any) error {
	annotations, ok := rawMap["annotations"].(map[string]any)
	if !ok {
		return fmt.Errorf("tool %q annotations object is missing", t.Name)
	}
	dhVal, dhExists := annotations["destructiveHint"]
	dh, dhBool := dhVal.(bool)
	if !dhExists || !dhBool || dh {
		return fmt.Errorf("tool %q annotations must explicitly contain destructiveHint: false, got %v", t.Name, dhVal)
	}
	ohVal, ohExists := annotations["openWorldHint"]
	oh, ohBool := ohVal.(bool)
	if !ohExists || !ohBool || oh {
		return fmt.Errorf("tool %q annotations must explicitly contain openWorldHint: false, got %v", t.Name, ohVal)
	}
	return nil
}

func hasOneOfOrAnyOf(m map[string]any) bool {
	for k, v := range m {
		if k == "oneOf" || k == "anyOf" {
			return true
		}
		if hasOneOfInValue(v) {
			return true
		}
	}
	return false
}

func hasOneOfInValue(v any) bool {
	switch typed := v.(type) {
	case map[string]any:
		return hasOneOfOrAnyOf(typed)
	case []any:
		return hasOneOfInSlice(typed)
	}
	return false
}

func hasOneOfInSlice(items []any) bool {
	for _, item := range items {
		if itemMap, ok := item.(map[string]any); ok && hasOneOfOrAnyOf(itemMap) {
			return true
		}
	}
	return false
}
