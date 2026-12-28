// Package releasepair owns the publishable CLI—control-plane pair: the
// authoritative release ledger, the OCI pair artifact, control-plane platform
// evidence, the capability-index build input and formal pair verification.
package releasepair

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strings"
	"unicode/utf8"
)

// decodeDocument decodes one UTF-8 JSON document and rejects trailing content
// or duplicate object keys.
func decodeDocument(data []byte) (any, error) {
	if !utf8.Valid(data) {
		return nil, errors.New("document is not valid UTF-8")
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	value, err := decodeJSONValue(decoder)
	if err != nil {
		return nil, err
	}
	if _, err := decoder.Token(); !errors.Is(err, io.EOF) {
		if err != nil {
			return nil, err
		}
		return nil, fmt.Errorf("document carries trailing content after the top-level value")
	}
	return value, nil
}

func decodeJSONValue(decoder *json.Decoder) (any, error) {
	token, err := decoder.Token()
	if err != nil {
		return nil, err
	}
	delim, isDelimiter := token.(json.Delim)
	if !isDelimiter {
		return token, nil
	}
	switch delim {
	case '{':
		object := map[string]any{}
		for decoder.More() {
			keyToken, err := decoder.Token()
			if err != nil {
				return nil, err
			}
			key, ok := keyToken.(string)
			if !ok {
				return nil, errors.New("object member name is not a string")
			}
			if _, seen := object[key]; seen {
				return nil, fmt.Errorf("duplicate object member %q", key)
			}
			value, err := decodeJSONValue(decoder)
			if err != nil {
				return nil, err
			}
			object[key] = value
		}
		if token, err := decoder.Token(); err != nil || token != json.Delim('}') {
			return nil, errors.New("object is not closed")
		}
		return object, nil
	case '[':
		array := []any{}
		for decoder.More() {
			value, err := decodeJSONValue(decoder)
			if err != nil {
				return nil, err
			}
			array = append(array, value)
		}
		if token, err := decoder.Token(); err != nil || token != json.Delim(']') {
			return nil, errors.New("array is not closed")
		}
		return array, nil
	default:
		return nil, fmt.Errorf("unexpected JSON delimiter %q", delim)
	}
}

// requireObject reads a decoded object document.
func requireObject(value any) (map[string]any, error) {
	object, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("expected a JSON object")
	}
	return object, nil
}

// requireExactMembers refuses missing or unknown document members.
func requireExactMembers(object map[string]any, members ...string) error {
	return requireFields(object, members, nil)
}

// requireFields refuses unknown members and requires the listed ones; optional
// members may be present but are not required.
func requireFields(object map[string]any, required, optional []string) error {
	for _, member := range required {
		if _, found := object[member]; !found {
			return fmt.Errorf("missing member %q", member)
		}
	}
	for member := range object {
		allowed := false
		for _, name := range required {
			if member == name {
				allowed = true
				break
			}
		}
		if allowed {
			continue
		}
		for _, name := range optional {
			if member == name {
				allowed = true
				break
			}
		}
		if !allowed {
			return fmt.Errorf("unexpected member %q", member)
		}
	}
	return nil
}

// requireString reads one required string member.
func requireString(object map[string]any, member string) (string, error) {
	value, ok := object[member].(string)
	if !ok {
		return "", fmt.Errorf("member %q is not a string", member)
	}
	return value, nil
}

// requireIntegerOne reads a required JSON integer member and requires it to be
// exactly 1 (the only released schema version).
func requireIntegerOne(object map[string]any, member string) error {
	number, ok := object[member].(json.Number)
	if !ok {
		return fmt.Errorf("member %q is not an integer", member)
	}
	if number.String() != "1" {
		return fmt.Errorf("member %q is %q, want the integer 1", member, number.String())
	}
	return nil
}

// isLowerHex64 reports whether text is exactly 64 lowercase hexadecimal
// characters (a digest without the sha256: prefix).
func isLowerHex64(text string) bool {
	if len(text) != 64 {
		return false
	}
	for index := 0; index < len(text); index++ {
		character := text[index]
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

// isFullCommitText reports whether text is a full 40-character lowercase hex
// Git commit.
func isFullCommitText(text string) bool {
	if len(text) != 40 {
		return false
	}
	for index := 0; index < len(text); index++ {
		character := text[index]
		if (character < '0' || character > '9') && (character < 'a' || character > 'f') {
			return false
		}
	}
	return true
}

// isDigestText reports whether text is sha256:<64 lowercase hex characters>.
func isDigestText(text string) bool {
	return strings.HasPrefix(text, "sha256:") && isLowerHex64(text[len("sha256:"):])
}

// isReleaseIDText reports whether text is a non-empty ASCII release identifier
// of letters, digits, dots, underscores and hyphens.
func isReleaseIDText(text string) bool {
	if text == "" {
		return false
	}
	for index := 0; index < len(text); index++ {
		character := text[index]
		isAlnum := (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9')
		if isAlnum || character == '.' || character == '_' || character == '-' {
			continue
		}
		return false
	}
	return true
}

// isAssetText reports whether text is a unique, non-empty asset file name of
// ASCII letters, digits, dots, underscores and hyphens, not a path segment.
func isAssetText(text string) bool {
	if text == "" || text == "." || text == ".." || text == PairLayerName {
		return false
	}
	for index := 0; index < len(text); index++ {
		character := text[index]
		isAlnum := (character >= 'a' && character <= 'z') || (character >= 'A' && character <= 'Z') || (character >= '0' && character <= '9')
		if isAlnum || character == '.' || character == '_' || character == '-' {
			continue
		}
		return false
	}
	return true
}
