package proto

import (
	"encoding/base64"
	"errors"
	"fmt"
	"unicode/utf8"
)

// EncBase64 marks a value written in base64 because it is not valid UTF-8,
// which JSON cannot carry: every encoder replaces such bytes with U+FFFD.
const EncBase64 = "b64"

// IsBinary reports whether a value has to be written in base64.
func IsBinary(v string) bool { return !utf8.ValidString(v) }

// EncodeValue is how a value is written in JSON, and the encoding to name
// beside it: none for text.
func EncodeValue(v string) (text, enc string) {
	if !IsBinary(v) {
		return v, ""
	}
	return base64.StdEncoding.EncodeToString([]byte(v)), EncBase64
}

// DecodeValue undoes EncodeValue. An encoding it does not know is an error:
// taking it for text would store something else than the writer meant.
func DecodeValue(text, enc string) (string, error) {
	switch enc {
	case "":
		return text, nil
	case EncBase64:
		raw, err := base64.StdEncoding.Strict().DecodeString(text)
		if err != nil {
			return "", fmt.Errorf("value is not valid base64: %w", err)
		}
		if len(text) != base64.StdEncoding.EncodedLen(len(raw)) {
			return "", errors.New("value is not valid base64: it has line breaks in it") // the decoder skips them
		}
		return string(raw), nil
	}
	return "", fmt.Errorf("unknown value encoding %q", enc)
}

// EncodedLen is how many bytes v occupies on the wire, quotes excluded.
func EncodedLen(v string) int {
	if IsBinary(v) {
		return base64.StdEncoding.EncodedLen(len(v))
	}
	return EscapedLen(v) - 2
}

// DescribeValue is what to show a person: the value itself, or the size of one
// that is not text. One that is encrypted has nothing to show.
func DescribeValue(v string) string {
	if PrivateKeyOf(v) != "" {
		return "(private)"
	}
	if IsBinary(v) {
		return fmt.Sprintf("(binary, %d bytes)", len(v))
	}
	return v
}
