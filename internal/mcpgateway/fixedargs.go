package mcpgateway

import (
	"bytes"
	"slices"

	"github.com/MoeForge/moego/json"
	"github.com/MoeForge/moego/ojson"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

// Fixed arguments are tool arguments a connector fills in itself, such as the
// linked Google account's address for workspace-mcp's user_google_email. The
// gateway removes them from the exposed input schemas and sets them on every
// call, overriding whatever the client sent.

// withoutFixedArgs returns tool with the fixed arguments removed from its
// input schema. The cached tool is not modified.
func withoutFixedArgs(tool *mcp.Tool, fixed map[string]string) *mcp.Tool {
	schema, ok := tool.InputSchema.(map[string]any)
	if !ok || len(fixed) == 0 {
		return tool
	}
	props, _ := schema["properties"].(map[string]any)
	required, _ := schema["required"].([]any)
	hit := false
	for name := range fixed {
		_, inProps := props[name]
		hit = hit || inProps || slices.Contains(required, any(name))
	}
	if !hit {
		return tool
	}
	nextSchema := make(map[string]any, len(schema))
	for k, v := range schema {
		nextSchema[k] = v
	}
	if props != nil {
		nextProps := make(map[string]any, len(props))
		for k, v := range props {
			if _, drop := fixed[k]; !drop {
				nextProps[k] = v
			}
		}
		nextSchema["properties"] = nextProps
	}
	if required != nil {
		nextRequired := make([]any, 0, len(required))
		for _, v := range required {
			if name, isString := v.(string); isString {
				if _, drop := fixed[name]; drop {
					continue
				}
			}
			nextRequired = append(nextRequired, v)
		}
		if len(nextRequired) == 0 {
			delete(nextSchema, "required")
		} else {
			nextSchema["required"] = nextRequired
		}
	}
	clone := *tool
	clone.InputSchema = nextSchema
	return &clone
}

// withFixedArgs sets the fixed arguments on a call's raw arguments. Arguments
// that are not a JSON object are left alone; the upstream rejects them.
func withFixedArgs(raw json.RawMessage, fixed map[string]string) json.RawMessage {
	if len(fixed) == 0 {
		return raw
	}
	if len(raw) == 0 || string(raw) == "null" {
		raw = json.RawMessage("{}")
	}
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(trimmed) {
		return raw
	}
	doc := ojson.NewDoc(trimmed)
	names := make([]string, 0, len(fixed))
	for name := range fixed {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		if err := doc.Set(ojson.Escape(name), fixed[name]); err != nil {
			return raw
		}
	}
	return doc.Bytes()
}
