// Package mountspec renders docker --mount values. The Docker CLI parses
// a --mount value as one CSV record, so a field containing a comma or a
// double quote must be quoted as a whole.
package mountspec

import "strings"

// Field renders one key=value field, CSV-quoting it when needed.
func Field(key, value string) string {
	f := key + "=" + value
	if !strings.ContainsAny(f, ",\"\r\n") {
		return f
	}
	return `"` + strings.ReplaceAll(f, `"`, `""`) + `"`
}

// Bind renders a bind mount; opts are appended verbatim.
func Bind(src, dst string, readonly bool, opts ...string) string {
	fields := []string{"type=bind", Field("src", src), Field("dst", dst)}
	if readonly {
		fields = append(fields, "readonly")
	}
	return strings.Join(append(fields, opts...), ",")
}
