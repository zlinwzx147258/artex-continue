package db

import "testing"

// TestF79MarshalStringArrayEscapesBackslash pins OCR 54. marshalStringArray
// builds a PostgreSQL text[] literal, not JSON: inside a double-quoted element a
// backslash escapes the next character exactly like the quote does. Only the
// quote was escaped, so an element containing a backslash was silently changed
// (`a\b` stored as `ab`) and one ending in a backslash escaped its own closing
// quote, corrupting the rest of the literal. marshalJSONBArray right above it
// already escaped both; this asserts the two now agree.
func TestF79MarshalStringArrayEscapesBackslash(t *testing.T) {
	cases := []struct {
		name string
		in   []string
		want string
	}{
		{"plain", []string{"a", "b", "c"}, `{"a","b","c"}`},
		{"empty list", nil, "{}"},
		{"backslash", []string{`a\b`}, `{"a\\b"}`},
		{"trailing backslash", []string{`a\`}, `{"a\\"}`},
		{"quote", []string{`a"b`}, `{"a\"b"}`},
		{"backslash then quote", []string{`a\"b`}, `{"a\\\"b"}`},
		{"double backslash", []string{`a\\b`}, `{"a\\\\b"}`},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := marshalStringArray(tc.in); got != tc.want {
				t.Errorf("marshalStringArray(%q) = %s, want %s", tc.in, got, tc.want)
			}
		})
	}
}

// TestF79StringArrayRoundTripThroughPostgres is the proof that matters: the
// literal is handed to PostgreSQL's own text[] input parser and the elements are
// read back with unnest. A pure-Go assertion on the produced string only shows
// the escaping looks plausible; this shows the database decodes it back to the
// original elements — which is what the fix is actually about.
func TestF79StringArrayRoundTripThroughPostgres(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })

	values := []string{
		`a\b`,            // mangled to "ab" before the fix
		`a\`,             // escaped its own closing quote → whole literal corrupted
		`a"b`,            // already worked, must keep working
		`a\"b`,           // backslash immediately before the quote
		`C:\path\to`,     // the realistic case: Windows-ish paths
		`plain`,          // unaffected
		`{}`,             // braces inside an element must stay data
		`a,b`,            // comma inside a quoted element must stay one element
		"tab\tnewline\n", // control characters
	}
	literal := marshalStringArray(values)
	rows, err := d.Query(`SELECT unnest($1::text[])`, literal)
	if err != nil {
		t.Fatalf("postgres rejected the array literal %s: %v", literal, err)
	}
	defer rows.Close()
	var got []string
	for rows.Next() {
		var v string
		if err := rows.Scan(&v); err != nil {
			t.Fatal(err)
		}
		got = append(got, v)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if len(got) != len(values) {
		t.Fatalf("element count changed: got %d (%q), want %d", len(got), got, len(values))
	}
	for i := range values {
		if got[i] != values[i] {
			t.Errorf("element %d round-tripped as %q, want %q", i, got[i], values[i])
		}
	}
}

// TestF79StringArrayEmptyIsEmptyArray guards the "{}" shortcut: it must decode as
// zero elements, not as one element holding an empty string.
func TestF79StringArrayEmptyIsEmptyArray(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })

	var n int
	if err := d.QueryRow(`SELECT cardinality($1::text[])`, marshalStringArray(nil)).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("empty list encoded with cardinality %d, want 0", n)
	}
}
