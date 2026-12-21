package helpers

import "testing"

func TestExtractServiceKeyFromRuleName(t *testing.T) {
	tests := []struct {
		name     string
		ruleName string
		expected string
	}{
		{
			name:     "standard rule name",
			ruleName: "default/web-service:http",
			expected: "default/web-service",
		},
		{
			name:     "rule with complex port name",
			ruleName: "production/database:mysql-3306",
			expected: "production/database",
		},
		{
			name:     "manual rule without colon",
			ruleName: "manual-port-forward",
			expected: "manual-port-forward",
		},
		{
			name:     "empty string",
			ruleName: "",
			expected: "",
		},
		{
			name:     "only colon",
			ruleName: ":",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := ExtractServiceKeyFromRuleName(tt.ruleName)
			if result != tt.expected {
				t.Errorf("extractServiceKeyFromRuleName(%q) = %q, expected %q", tt.ruleName, result, tt.expected)
			}
		})
	}
}
