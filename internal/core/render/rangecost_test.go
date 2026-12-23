// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

package render

import (
	"errors"
	"fmt"
	"testing"
	"time"
)

// Ranging a map sorts all of its keys before the first pass, so the
// keys are charged and not only the passes. Without that a {{break}}
// bought a sort of the whole map for one iteration.
func TestRangingAMapIsChargedForItsKeys(t *testing.T) {
	m := map[string]any{}
	for i := range 60000 {
		m[fmt.Sprintf("k%d", i)] = 1
	}

	r := &Renderer{MissingKeyBehavior: MissingKeyZero}
	for _, body := range []string{
		"{{range 100000}}{{range $.m}}{{break}}{{end}}{{end}}",
		"{{range 100000}}{{range $k, $v := $.m}}{{break}}{{end}}{{end}}",
	} {
		start := time.Now()
		_, err := r.Render(&Input{Subject: "s", Text: body}, map[string]any{"m": m})
		if !errors.Is(err, ErrTooManyIterations) {
			t.Errorf("%s: err = %v, want the iteration limit", body, err)
		}

		// Unbounded this is about an hour.
		if took := time.Since(start); took > 20*time.Second {
			t.Errorf("%s: refused after %v", body, took)
		}
	}
}

// index hashes its key, so a long one in a loop is work the iteration
// count does not see.
func TestIndexIsChargedForItsKeys(t *testing.T) {
	r := &Renderer{MissingKeyBehavior: MissingKeyZero}
	long := string(make([]byte, 1<<20))
	_, err := r.Render(&Input{Subject: "s", Text: "{{range 900000}}{{if index $.m $.k}}{{end}}{{end}}"},
		map[string]any{"m": map[string]any{"a": 1}, "k": long})
	if !errors.Is(err, ErrTooMuchText) {
		t.Errorf("err = %v, want the text limit", err)
	}
}

// The planted calls change nothing an author sees.
func TestRangeAndIndexStillRenderTheSame(t *testing.T) {
	data := map[string]any{
		"m":     map[string]any{"b": 2, "a": 1},
		"l":     []any{"x", map[string]any{"n": "deep"}},
		"n":     3,
		"empty": map[string]any{},
		"nul":   nil,
		"at":    1,
		"s":     "abc",
	}
	for body, want := range map[string]string{
		"{{range $k, $v := .m}}{{$k}}={{$v}} {{end}}":                  "a=1 b=2 ",
		"{{range .m}}{{.}} {{end}}":                                    "1 2 ",
		"{{range $i, $e := .l}}{{$i}}{{end}}":                          "01",
		"{{range .n}}x{{end}}":                                         "xxx",
		"{{range 2}}y{{end}}":                                          "yy",
		"{{range .empty}}x{{else}}none{{end}}":                         "none",
		"{{range .nul}}x{{else}}none{{end}}":                           "none",
		"{{range .missing}}x{{else}}none{{end}}":                       "none",
		"{{range .missing.deep}}x{{else}}none{{end}}":                  "none",
		"{{$x := 0}}{{range $x = .l}}{{end}}ok":                        "ok",
		"{{range slice .l 0 1}}{{.}}{{end}}":                           "x",
		"{{range (index .l 1)}}{{.}}{{end}}":                           "deep",
		"{{index .m \"a\"}}{{index .l 1 \"n\"}}{{index .l .at \"n\"}}": "1deepdeep",
		"{{index .s 0}}":                                               "97",
		"[{{index .m \"zz\"}}]":                                        "[]",
		"{{with index .m \"zz\"}}x{{else}}none{{end}}":                 "none",
	} {
		out, err := (&Renderer{MissingKeyBehavior: MissingKeyZero}).Render(
			&Input{Subject: "s", Text: body, HTML: "<p>" + body + "</p>"}, data)
		if err != nil {
			t.Errorf("%s: %v", body, err)

			continue
		}

		if out.Text != want {
			t.Errorf("%s: text %q, want %q", body, out.Text, want)
		}

		if out.HTML != "<p>"+want+"</p>" {
			t.Errorf("%s: html %q, want %q", body, out.HTML, want)
		}
	}
}
