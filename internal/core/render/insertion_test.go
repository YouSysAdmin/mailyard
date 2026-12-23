// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package render

import (
	"strings"
	"testing"
)

// Lowering some letters changes their length, so an insertion point
// found in a lowered copy is not one in the original.
func TestTheStyleBlockLandsOnTheTagWhateverTheTitle(t *testing.T) {
	for _, title := range []string{
		"plain",
		strings.Repeat("\u0130", 40), // shrinks when lowered
		strings.Repeat("\u023a", 80), // grows when lowered
	} {
		for _, tc := range []struct{ html, after string }{
			{"<html><HEAD><title>" + title + "</title></HEAD><body>x</body></html>", "</title>"},
			{"<p>" + title + "</p><BODY class=\"a\">x", "<BODY class=\"a\">"},
			{"<p>" + title + "</p></BODY>", "</p>"},
		} {
			at, ok := styleInsertionPoint(tc.html)
			if !ok {
				t.Errorf("%q: no insertion point", tc.html)

				continue
			}

			if !strings.HasSuffix(tc.html[:at], tc.after) {
				t.Errorf("inserted after %q, want after %q", tc.html[:at], tc.after)
			}
		}
	}
}
