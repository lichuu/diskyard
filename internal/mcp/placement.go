package mcp

func placementSchema() map[string]any {
	tier := map[string]any{"type": "object", "required": []string{"directories", "reserveBytes"}, "properties": map[string]any{
		"directories":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"reserveBytes": map[string]any{"type": "integer", "minimum": 0},
	}}
	rule := map[string]any{"type": "object", "required": []string{"clientPath", "primary", "direction"}, "properties": map[string]any{
		"clientPath": map[string]any{"type": "string"},
		"primary":    tier, "secondary": tier,
		"direction":           map[string]any{"type": "string", "enum": []string{"off", "to_primary", "to_secondary"}},
		"recoveryTargetBytes": map[string]any{"type": "integer"},
	}}
	return map[string]any{"type": "object", "required": []string{"proposed"}, "properties": map[string]any{"proposed": rule}}
}
