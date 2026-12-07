package util

import (
	"bytes"
	"encoding/json"
	"strconv"
	"strings"
)

const emptyClaudeToolInputSchema = `{"type":"object","properties":{}}`

// NormalizeClaudeToolInputSchema makes a JSON Schema compatible with Claude's
// requirement that a tool input schema is an object without root-level unions.
func NormalizeClaudeToolInputSchema(schema []byte) []byte {
	var root map[string]json.RawMessage
	if len(schema) == 0 || json.Unmarshal(schema, &root) != nil || root == nil {
		return []byte(emptyClaudeToolInputSchema)
	}

	properties := claudeSchemaObject(root["properties"])
	for _, unionName := range []string{"anyOf", "oneOf", "allOf"} {
		unionRaw, exists := root[unionName]
		if !exists {
			continue
		}
		delete(root, unionName)

		var branches []json.RawMessage
		if json.Unmarshal(unionRaw, &branches) != nil {
			continue
		}
		if unionName == "allOf" {
			for _, branchRaw := range branches {
				var branch map[string]json.RawMessage
				if json.Unmarshal(branchRaw, &branch) != nil || !claudeSchemaCanBeObject(branch) {
					continue
				}
				for name, property := range claudeSchemaObject(branch["properties"]) {
					if _, existsProp := properties[name]; !existsProp {
						properties[name] = property
					}
				}
				mergeClaudeSchemaRequired(root, branch["required"])
			}
			continue
		}

		unionProperties := make(map[string][]json.RawMessage)
		objectBranchCount := 0
		for _, branchRaw := range branches {
			var branch map[string]json.RawMessage
			if json.Unmarshal(branchRaw, &branch) != nil || !claudeSchemaCanBeObject(branch) {
				continue
			}
			objectBranchCount++
			for name, property := range claudeSchemaObject(branch["properties"]) {
				unionProperties[name] = append(unionProperties[name], property)
			}
		}
		for name, alternatives := range unionProperties {
			property := mergeClaudeUnionProperties(alternatives)
			if rootProp, existsProp := properties[name]; !existsProp {
				properties[name] = property
			} else if len(alternatives) == objectBranchCount {
				properties[name] = mergeClaudeRootAndUnionProperty(rootProp, property)
			}
		}
	}

	root["type"] = json.RawMessage(`"object"`)
	propertiesRaw, errMarshalProperties := json.Marshal(properties)
	if errMarshalProperties != nil {
		return []byte(emptyClaudeToolInputSchema)
	}
	root["properties"] = propertiesRaw

	normalized, errMarshalRoot := json.Marshal(root)
	if errMarshalRoot != nil {
		return []byte(emptyClaudeToolInputSchema)
	}
	return normalized
}

// mergeClaudeUnionProperties keeps the constraints common to the object branches.
// Collect discrete values once so a long discriminator list is never re-encoded
// after each additional branch.
func mergeClaudeUnionProperties(alternatives []json.RawMessage) json.RawMessage {
	if len(alternatives) == 1 {
		return alternatives[0]
	}
	var first json.RawMessage
	var shared map[string]json.RawMessage
	var types []string
	seenTypes := make(map[string]bool)
	var valueGroups [][]json.RawMessage
	allTyped, allDiscrete := true, true
	var count int
	for _, raw := range alternatives {
		var prop map[string]json.RawMessage
		if json.Unmarshal(raw, &prop) != nil || prop == nil {
			if bytes.Equal(bytes.TrimSpace(raw), []byte("false")) {
				continue
			}
			// A true schema accepts any value.
			return raw
		}
		count++
		if count == 1 {
			first = raw
			shared = make(map[string]json.RawMessage, len(prop))
			for key, value := range prop {
				switch key {
				case "type", "enum", "const":
				default:
					shared[key] = value
				}
			}
		} else {
			for key, value := range shared {
				if key == "title" || key == "description" {
					continue
				}
				if next, ok := prop[key]; !ok || canonicalJSONKey(value) != canonicalJSONKey(next) {
					delete(shared, key)
				}
			}
			for _, key := range []string{"title", "description"} {
				if shared[key] == nil && prop[key] != nil {
					shared[key] = prop[key]
				}
			}
		}
		if allTyped {
			branchTypes, ok := claudeSchemaTypes(prop["type"])
			allTyped = ok && len(branchTypes) > 0
			for _, name := range branchTypes {
				if !seenTypes[name] {
					types = append(types, name)
					seenTypes[name] = true
				}
			}
		}
		if allDiscrete {
			values, ok := claudeSchemaDiscreteValues(prop)
			allDiscrete = ok
			if ok {
				valueGroups = append(valueGroups, values)
			}
		}
	}
	switch count {
	case 0:
		return json.RawMessage("false")
	case 1:
		return first
	}
	if allTyped {
		var value any = types
		if len(types) == 1 {
			value = types[0]
		}
		shared["type"], _ = json.Marshal(value)
	}
	if allDiscrete {
		values := deduplicateJSONValues(valueGroups...)
		if len(values) == 0 {
			return json.RawMessage("false")
		}
		shared["enum"], _ = json.Marshal(values)
	}
	// All values came from the decoded schema.
	merged, errMarshal := json.Marshal(shared)
	if errMarshal != nil {
		return first
	}
	return merged
}

// mergeClaudeRootAndUnionProperty combines a root-level property definition with
// the reconciled property schema produced by an anyOf/oneOf whose object branches
// all declare that property (conjunction: root AND union).
func mergeClaudeRootAndUnionProperty(rootProp, unionProp json.RawMessage) json.RawMessage {
	var rootObj map[string]json.RawMessage
	if json.Unmarshal(rootProp, &rootObj) != nil || rootObj == nil {
		var boolSchema bool
		if json.Unmarshal(rootProp, &boolSchema) == nil && boolSchema {
			return unionProp
		}
		return rootProp
	}

	var unionObj map[string]json.RawMessage
	if json.Unmarshal(unionProp, &unionObj) != nil || unionObj == nil {
		if bytes.Equal(bytes.TrimSpace(unionProp), []byte("false")) {
			return unionProp
		}
		return rootProp
	}

	unionValues, hasUnion := claudeSchemaDiscreteValues(unionObj)
	rootValues, hasRoot := claudeSchemaDiscreteValues(rootObj)

	changed := false
	if _, hasRootType := rootObj["type"]; !hasRootType {
		if unionType, hasUnionType := unionObj["type"]; hasUnionType {
			rootObj["type"] = unionType
			changed = true
		}
	}

	if hasUnion {
		var effective []json.RawMessage
		if !hasRoot {
			effective = deduplicateJSONValues(unionValues)
		} else {
			unionSet := make(map[string]struct{}, len(unionValues))
			for _, val := range unionValues {
				unionSet[canonicalJSONKey(val)] = struct{}{}
			}
			effective = make([]json.RawMessage, 0, len(rootValues))
			seen := make(map[string]struct{}, len(rootValues))
			for _, val := range rootValues {
				key := canonicalJSONKey(val)
				if _, allowed := unionSet[key]; !allowed {
					continue
				}
				if _, duplicate := seen[key]; duplicate {
					continue
				}
				seen[key] = struct{}{}
				effective = append(effective, bytes.TrimSpace(val))
			}
		}
		if len(effective) == 0 {
			return json.RawMessage("false")
		}
		if enumRaw, errMarshalEnum := json.Marshal(effective); errMarshalEnum == nil {
			delete(rootObj, "const")
			rootObj["enum"] = enumRaw
			changed = true
		}
	}

	if !changed {
		return rootProp
	}
	merged, errMarshal := json.Marshal(rootObj)
	if errMarshal != nil {
		return rootProp
	}
	return merged
}

func claudeSchemaTypes(raw json.RawMessage) ([]string, bool) {
	var single string
	if json.Unmarshal(raw, &single) == nil {
		return []string{single}, true
	}
	var list []string
	if json.Unmarshal(raw, &list) == nil {
		return list, true
	}
	return nil, false
}

// claudeSchemaDiscreteValues extracts the effective discrete values allowed by
// a schema object's "enum" and/or "const" keywords. When both are declared on
// the same schema object, their intersection is returned.
func claudeSchemaDiscreteValues(obj map[string]json.RawMessage) ([]json.RawMessage, bool) {
	var enumValues []json.RawMessage
	hasEnum := false
	if enumRaw, ok := obj["enum"]; ok {
		if json.Unmarshal(enumRaw, &enumValues) == nil {
			hasEnum = true
		}
	}
	constRaw, hasConst := obj["const"]
	if hasEnum && hasConst {
		constKey := canonicalJSONKey(constRaw)
		for _, val := range enumValues {
			if canonicalJSONKey(val) == constKey {
				return []json.RawMessage{constRaw}, true
			}
		}
		return []json.RawMessage{}, true
	}
	if hasEnum {
		return enumValues, true
	}
	if hasConst {
		return []json.RawMessage{constRaw}, true
	}
	return nil, false
}

func deduplicateJSONValues(groups ...[]json.RawMessage) []json.RawMessage {
	total := 0
	for _, group := range groups {
		total += len(group)
	}
	merged := make([]json.RawMessage, 0, total)
	seen := make(map[string]struct{}, total)
	for _, group := range groups {
		for _, val := range group {
			key := canonicalJSONKey(val)
			if _, duplicate := seen[key]; duplicate {
				continue
			}
			seen[key] = struct{}{}
			merged = append(merged, bytes.TrimSpace(val))
		}
	}
	return merged
}

// canonicalJSONKey treats JSON numbers by value while preserving exact integers.
func canonicalJSONKey(raw json.RawMessage) string {
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value any
	if errDecode := decoder.Decode(&value); errDecode != nil {
		return string(bytes.TrimSpace(raw))
	}
	encoded, errMarshal := json.Marshal(normalizeClaudeSchemaNumbers(value))
	if errMarshal != nil {
		return string(bytes.TrimSpace(raw))
	}
	return string(encoded)
}

func normalizeClaudeSchemaNumbers(value any) any {
	switch v := value.(type) {
	case json.Number:
		return canonicalClaudeSchemaNumber(v)
	case []any:
		for i, child := range v {
			v[i] = normalizeClaudeSchemaNumbers(child)
		}
	case map[string]any:
		for key, child := range v {
			v[key] = normalizeClaudeSchemaNumbers(child)
		}
	}
	return value
}

// Keep significant digits and a decimal exponent without expanding powers of ten.
func canonicalClaudeSchemaNumber(number json.Number) json.Number {
	digits, negative := strings.CutPrefix(string(number), "-")
	var exponent int64
	if i := strings.IndexAny(digits, "eE"); i >= 0 {
		exp, errParse := strconv.ParseInt(digits[i+1:], 10, 32)
		if errParse != nil {
			// Preserve an extreme exponent verbatim.
			return number
		}
		exponent = exp
		digits = digits[:i]
	}
	integer, fraction, _ := strings.Cut(digits, ".")
	digits = strings.TrimLeft(integer+fraction, "0")
	if digits == "" {
		return json.Number("0")
	}
	significant := strings.TrimRight(digits, "0")
	exponent += int64(len(digits)-len(significant)) - int64(len(fraction))
	if negative {
		significant = "-" + significant
	}
	return json.Number(significant + "e" + strconv.FormatInt(exponent, 10))
}

func claudeSchemaObject(raw json.RawMessage) map[string]json.RawMessage {
	object := make(map[string]json.RawMessage)
	if len(raw) == 0 {
		return object
	}
	if errUnmarshal := json.Unmarshal(raw, &object); errUnmarshal != nil || object == nil {
		return make(map[string]json.RawMessage)
	}
	return object
}

func claudeSchemaCanBeObject(schema map[string]json.RawMessage) bool {
	typeRaw, exists := schema["type"]
	if !exists {
		return true
	}

	var schemaType string
	if json.Unmarshal(typeRaw, &schemaType) == nil {
		return schemaType == "object"
	}

	var schemaTypes []string
	if json.Unmarshal(typeRaw, &schemaTypes) != nil {
		return false
	}
	for _, candidate := range schemaTypes {
		if candidate == "object" {
			return true
		}
	}
	return false
}

func mergeClaudeSchemaRequired(root map[string]json.RawMessage, branchRequired json.RawMessage) {
	var required []string
	if rootRequired, exists := root["required"]; exists {
		if errUnmarshal := json.Unmarshal(rootRequired, &required); errUnmarshal != nil {
			required = nil
		}
	}

	var branchNames []string
	if json.Unmarshal(branchRequired, &branchNames) != nil {
		return
	}

	seen := make(map[string]struct{}, len(required)+len(branchNames))
	for _, name := range required {
		seen[name] = struct{}{}
	}
	for _, name := range branchNames {
		if _, exists := seen[name]; exists {
			continue
		}
		required = append(required, name)
		seen[name] = struct{}{}
	}
	if len(required) == 0 {
		return
	}
	requiredRaw, errMarshal := json.Marshal(required)
	if errMarshal == nil {
		root["required"] = requiredRaw
	}
}
