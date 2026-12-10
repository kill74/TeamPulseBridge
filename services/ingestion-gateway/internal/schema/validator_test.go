package schema

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidator_Validate(t *testing.T) {
	// Create a temporary schema directory
	tmpDir, err := os.MkdirTemp("", "schema-test-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	// Create a test schema
	schemaData := `{
		"type": "object",
		"required": ["event", "id"]
	}`
	err = os.WriteFile(filepath.Join(tmpDir, "github.json"), []byte(schemaData), 0644)
	require.NoError(t, err)

	v, err := NewValidator(tmpDir)
	require.NoError(t, err)

	tests := []struct {
		name    string
		source  string
		body    string
		wantErr bool
	}{
		{
			name:    "valid github payload",
			source:  "github",
			body:    `{"event":"push", "id":"123"}`,
			wantErr: false,
		},
		{
			name:    "missing required field",
			source:  "github",
			body:    `{"event":"push"}`,
			wantErr: true,
		},
		{
			name:    "invalid json",
			source:  "github",
			body:    `{"event":"push",`,
			wantErr: true,
		},
		{
			name:    "not an object",
			source:  "github",
			body:    `[1, 2, 3]`,
			wantErr: true,
		},
		{
			name:    "no schema for source",
			source:  "slack",
			body:    `{"anything":true}`,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := v.Validate(tt.source, []byte(tt.body))
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// Declared property types must actually be enforced: a present field with
// the wrong JSON type rejects, while null counts as present for required
// but fails a declared type check.
func TestValidator_EnforcesPropertyTypes(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "schema-types-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	schemaData := `{
		"type": "object",
		"required": ["event", "id", "count", "flag", "meta", "tags"],
		"properties": {
			"event": {"type": "string"},
			"id": {"type": "string"},
			"count": {"type": "number"},
			"flag": {"type": "boolean"},
			"meta": {"type": "object"},
			"tags": {"type": "array"}
		}
	}`
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "github.json"), []byte(schemaData), 0644))

	v, err := NewValidator(tmpDir)
	require.NoError(t, err)

	tests := []struct {
		name    string
		body    string
		wantErr bool
	}{
		{
			name:    "all types match",
			body:    `{"event":"push","id":"123","count":3,"flag":true,"meta":{"a":1},"tags":["x"]}`,
			wantErr: false,
		},
		{
			name:    "string field as number rejects",
			body:    `{"event":"push","id":123,"count":3,"flag":true,"meta":{},"tags":[]}`,
			wantErr: true,
		},
		{
			name:    "number field as string rejects",
			body:    `{"event":"push","id":"1","count":"3","flag":true,"meta":{},"tags":[]}`,
			wantErr: true,
		},
		{
			name:    "boolean field as string rejects",
			body:    `{"event":"push","id":"1","count":3,"flag":"yes","meta":{},"tags":[]}`,
			wantErr: true,
		},
		{
			name:    "object field as array rejects",
			body:    `{"event":"push","id":"1","count":3,"flag":true,"meta":[],"tags":[]}`,
			wantErr: true,
		},
		{
			name:    "array field as object rejects",
			body:    `{"event":"push","id":"1","count":3,"flag":true,"meta":{},"tags":{}}`,
			wantErr: true,
		},
		{
			name:    "null fails declared type",
			body:    `{"event":null,"id":"1","count":3,"flag":true,"meta":{},"tags":[]}`,
			wantErr: true,
		},
		{
			name:    "missing required rejects",
			body:    `{"event":"push","id":"1","count":3,"flag":true,"meta":{}}`,
			wantErr: true,
		},
		{
			name:    "extra undeclared fields allowed",
			body:    `{"event":"push","id":"1","count":3,"flag":true,"meta":{},"tags":[],"extra":42}`,
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := v.Validate("github", []byte(tt.body))
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
		})
	}
}

// Null counts as present for required when no type is declared.
func TestValidator_NullPresentWithoutDeclaredType(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "schema-null-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	schemaData := `{"type":"object","required":["event"]}`
	require.NoError(t, os.WriteFile(filepath.Join(tmpDir, "github.json"), []byte(schemaData), 0644))

	v, err := NewValidator(tmpDir)
	require.NoError(t, err)
	assert.NoError(t, v.Validate("github", []byte(`{"event":null}`)))
	assert.Error(t, v.Validate("github", []byte(`{}`)))
}

func TestValidator_LoadSchemas_EmptyDir(t *testing.T) {
	tmpDir, err := os.MkdirTemp("", "schema-empty-*")
	require.NoError(t, err)
	defer os.RemoveAll(tmpDir)

	v, err := NewValidator(tmpDir)
	require.Error(t, err)
	assert.Nil(t, v)
}

func TestValidator_NoSchemaPath(t *testing.T) {
	v, err := NewValidator("")
	require.NoError(t, err)
	assert.NotNil(t, v)

	err = v.Validate("any", []byte(`{"a":1}`))
	assert.NoError(t, err)
}
