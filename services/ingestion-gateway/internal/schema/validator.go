package schema

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
)

type Validator struct {
	mu      sync.RWMutex
	schemas map[string]*jsonSchema
}

type jsonSchema struct {
	Required   []string                   `json:"required"`
	Type       string                     `json:"type"`
	Properties map[string]json.RawMessage `json:"properties"`
	// propertyTypes holds declared JSON-schema types ("string", "number",
	// ...) per property that declares one at load time.
	propertyTypes map[string]string `json:"-"`
}

func NewValidator(schemaPath string) (*Validator, error) {
	v := &Validator{
		schemas: make(map[string]*jsonSchema),
	}

	if schemaPath == "" {
		return v, nil
	}

	if err := v.loadSchemas(schemaPath); err != nil {
		return nil, fmt.Errorf("load schemas: %w", err)
	}

	return v, nil
}

func (v *Validator) loadSchemas(schemaPath string) error {
	files, err := filepath.Glob(filepath.Join(schemaPath, "*.json"))
	if err != nil {
		return fmt.Errorf("glob schema files: %w", err)
	}
	if len(files) == 0 {
		return fmt.Errorf("no schema files found in %s", schemaPath)
	}

	for _, file := range files {
		source := filepath.Base(file)
		source = source[:len(source)-len(filepath.Ext(source))]

		data, err := os.ReadFile(file)
		if err != nil {
			return fmt.Errorf("read schema file %s: %w", file, err)
		}

		var schema jsonSchema
		if err := json.Unmarshal(data, &schema); err != nil {
			return fmt.Errorf("parse schema file %s: %w", file, err)
		}
		schema.propertyTypes = make(map[string]string, len(schema.Properties))
		for name, raw := range schema.Properties {
			if typ := declaredPropertyType(raw); typ != "" {
				schema.propertyTypes[name] = typ
			}
		}

		v.schemas[source] = &schema
	}

	return nil
}

// declaredPropertyType extracts the "type" from a property schema such as
// {"type":"string"} (also accepting a bare "string"). Unsupported shapes
// (e.g. a type union array) return "" and are left unconstrained.
func declaredPropertyType(raw json.RawMessage) string {
	var obj struct {
		Type string `json:"type"`
	}
	if err := json.Unmarshal(raw, &obj); err == nil && obj.Type != "" {
		return obj.Type
	}
	var shorthand string
	if err := json.Unmarshal(raw, &shorthand); err == nil {
		return shorthand
	}
	return ""
}

func (v *Validator) Validate(source string, body []byte) error {
	v.mu.RLock()
	schema, exists := v.schemas[source]
	v.mu.RUnlock()

	// Unknown sources pass: there is no schema to enforce against.
	if !exists {
		return nil
	}

	if schema.Type != "object" {
		if !json.Valid(body) {
			return fmt.Errorf("invalid JSON")
		}
		return nil
	}

	// Fast path: with nothing required and no declared property types the
	// only constraint is "valid JSON object" — json.Valid is alloc-free
	// where validateObject would decode the whole tree into a map.
	if len(schema.Required) == 0 && len(schema.propertyTypes) == 0 {
		if trimmed := bytes.TrimSpace(body); len(trimmed) == 0 || trimmed[0] != '{' || !json.Valid(body) {
			return fmt.Errorf("invalid JSON object")
		}
		return nil
	}

	return validateObject(body, schema)
}

// validateObject decodes body as a JSON object and enforces the schema:
// required fields must be present (a null value counts as present) and
// any property with a declared type must match it (null fails the check).
func validateObject(body []byte, schema *jsonSchema) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var doc map[string]any
	if err := dec.Decode(&doc); err != nil {
		return fmt.Errorf("invalid JSON object: %w", err)
	}
	if doc == nil {
		// "null" decodes into a nil map without error.
		return fmt.Errorf("invalid JSON object")
	}
	// Reject trailing data after the object (json.Unmarshal parity).
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		if err != nil {
			return fmt.Errorf("invalid JSON: %w", err)
		}
		return fmt.Errorf("invalid JSON: trailing data")
	}

	for _, field := range schema.Required {
		if _, ok := doc[field]; !ok {
			return fmt.Errorf("missing required field: %s", field)
		}
	}
	for name, want := range schema.propertyTypes {
		value, present := doc[name]
		if !present {
			continue
		}
		if !matchesJSONType(value, want) {
			return fmt.Errorf("field %s: expected type %s, got %s", name, want, jsonTypeName(value))
		}
	}
	return nil
}

func matchesJSONType(value any, want string) bool {
	switch want {
	case "string":
		_, ok := value.(string)
		return ok
	case "number":
		_, ok := value.(json.Number)
		return ok
	case "integer":
		n, ok := value.(json.Number)
		if !ok {
			return false
		}
		_, err := n.Int64()
		return err == nil
	case "boolean":
		_, ok := value.(bool)
		return ok
	case "object":
		_, ok := value.(map[string]any)
		return ok
	case "array":
		_, ok := value.([]any)
		return ok
	case "null":
		return value == nil
	default:
		// Empty/unknown declared type: unconstrained.
		return true
	}
}

func jsonTypeName(value any) string {
	switch value.(type) {
	case nil:
		return "null"
	case string:
		return "string"
	case json.Number:
		return "number"
	case bool:
		return "boolean"
	case map[string]any:
		return "object"
	case []any:
		return "array"
	default:
		return "unknown"
	}
}
