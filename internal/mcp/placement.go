package mcp

// placementRuleSchema is the JSON shape of one proposed rule, shared by the
// preview tool and the draft-saving tools.
func placementRuleSchema() map[string]any {
	tier := map[string]any{"type": "object", "required": []string{"directories", "reserveBytes"}, "properties": map[string]any{
		"directories":  map[string]any{"type": "array", "items": map[string]any{"type": "string"}},
		"reserveBytes": map[string]any{"type": "integer", "minimum": 0},
	}}
	return map[string]any{"type": "object", "required": []string{"clientPath", "primary", "direction"}, "properties": map[string]any{
		"clientPath": map[string]any{"type": "string"},
		"primary":    tier, "secondary": tier,
		"direction":           map[string]any{"type": "string", "enum": []string{"off", "to_primary", "to_secondary"}},
		"recoveryTargetBytes": map[string]any{"type": "integer"},
	}}
}

func placementSchema() map[string]any {
	return map[string]any{"type": "object", "required": []string{"proposed"}, "properties": map[string]any{"proposed": placementRuleSchema()}}
}
