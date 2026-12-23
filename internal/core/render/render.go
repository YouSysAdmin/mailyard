// Mailyard, Copyright (c) 2021-2026 YouSysAdmin

// Package render turns a stored template into deliverable content.
//
// Three things happen to a localization on its way out: the friendly
// {{ name }} syntax an author writes becomes Go template syntax
// (normalize.go), the result is executed against the caller's data, and
// a stylesheet is folded into the HTML as inline attributes because mail
// clients discard style blocks.
//
// THE SUBJECT AND TEXT GO THROUGH text/template AND THE BODY THROUGH
// html/template, which is not a detail: the body is the only one of the
// three that a browser will interpret, so it is the only one where a
// value carrying markup has to be escaped. Running the subject through
// html/template instead would escape an ampersand in somebody's name and
// deliver it that way.
package render

import (
	"bytes"
	"errors"
	"fmt"
	htmltmpl "html/template"
	"io"
	"regexp"
	"strings"
	texttmpl "text/template"
	"text/template/parse"

	"github.com/vanng822/go-premailer/premailer"
)

// What to do about a template referencing data the caller did not send.
// These are Go's own "missingkey" values, named here so callers do not
// pass template option strings around.
const (
	MissingKeyError   = "error"   // fail the render
	MissingKeyZero    = "zero"    // use the zero value
	MissingKeyInvalid = "invalid" // render "<no value>"
)

// Renderer renders templates.
//
// The zero value fails on a missing key. That is the safe default for a
// thing that produces mail: rendering a blank where a name should be is
// a message that goes out wrong, and nobody finds out.
type Renderer struct {
	MissingKeyBehavior string
}

// Input is one renderable localization plus the stylesheet it was
// written against.
type Input struct {
	Subject string
	HTML    string
	Text    string
	CSS     string
}

// Output is the rendered result, ready for the message builder.
type Output struct {
	Subject string `json:"subject"`
	HTML    string `json:"html"`
	Text    string `json:"text"`
}

// Render executes the three templates against data.
//
// An empty HTML or text template stays empty rather than rendering to
// "": a localization with no text part must not produce a message
// claiming to have one.
func (r *Renderer) Render(input *Input, data map[string]any) (*Output, error) {
	onMissing := r.missingKey()
	data = wholeNumbers(data)

	subject, err := plainTemplate(input.Subject, data, onMissing)
	if err != nil {
		return nil, fmt.Errorf("render subject: %w", err)
	}

	out := &Output{Subject: subject}

	if input.HTML != "" {
		body, err := escapingTemplate(input.HTML, data, onMissing)
		if err != nil {
			return nil, fmt.Errorf("render html: %w", err)
		}

		if input.CSS != "" {
			body = InlineCSS(body, input.CSS)
		}

		out.HTML = body
	}

	if input.Text != "" {
		out.Text, err = plainTemplate(input.Text, data, onMissing)
		if err != nil {
			return nil, fmt.Errorf("render text: %w", err)
		}
	}

	return out, nil
}

// missingKey answers a valid template option whatever the field holds,
// so a caller that sets nothing, or sets nonsense, gets the safe one.
func (r *Renderer) missingKey() string {
	switch r.MissingKeyBehavior {
	case MissingKeyZero, MissingKeyInvalid:
		return r.MissingKeyBehavior
	default:
		return MissingKeyError
	}
}

// runnable is the half of a parsed template that both stdlib packages
// share. text/template and html/template have no common type - their
// Parse methods return their own - so the pair below differs only in
// which one it calls, and everything after that is this interface.
type runnable interface {
	Execute(w io.Writer, data any) error
}

// structuralError prefers the error a parse without function checks
// gives. Normalize cannot add the dots to a source that does not
// parse, so the checked parse then reports the first bare name as an
// undefined function - `Hi {{ name` read as "function name not
// defined" where the mistake is the missing braces.
func structuralError(src string, err error) error {
	t := parse.New("t")
	t.Mode = parse.SkipFuncCheck
	if _, perr := t.Parse(src, "", "", map[string]*parse.Tree{}); perr != nil {
		return perr
	}

	return err
}

// parsePlain parses text that nothing will interpret, with the budget
// planted and the function map attached.
func parsePlain(src, onMissing string) (*texttmpl.Template, error) {
	t, err := texttmpl.New("t").Option("missingkey=" + onMissing).Parse(Normalize(src))
	if err != nil {
		return nil, fmt.Errorf("template parse error: %w", structuralError(src, err))
	}

	trees := map[string]*parse.Tree{}
	for _, tt := range t.Templates() {
		trees[tt.Name()] = tt.Tree
	}

	funcs, err := plant(trees, onMissing == MissingKeyZero)
	if err != nil {
		return nil, fmt.Errorf("template parse error: %w", err)
	}

	return t.Funcs(funcs), nil
}

// parseEscaping is parsePlain for markup.
func parseEscaping(src, onMissing string) (*htmltmpl.Template, error) {
	t, err := htmltmpl.New("t").Option("missingkey=" + onMissing).Parse(Normalize(src))
	if err != nil {
		return nil, fmt.Errorf("template parse error: %w", structuralError(src, err))
	}

	trees := map[string]*parse.Tree{}
	for _, tt := range t.Templates() {
		trees[tt.Name()] = tt.Tree
	}

	funcs, err := plant(trees, onMissing == MissingKeyZero)
	if err != nil {
		return nil, fmt.Errorf("template parse error: %w", err)
	}

	return t.Funcs(funcs), nil
}

// plainTemplate renders text that nothing will interpret.
func plainTemplate(src string, data map[string]any, onMissing string) (string, error) {
	t, err := parsePlain(src, onMissing)
	if err != nil {
		return "", err
	}

	out, err := execute(t, data)
	if err != nil {
		return "", err
	}

	// text/template prints a missing key of a map[string]any as
	// "<no value>" even under missingkey=zero: the zero value of any is
	// nil, and nil prints as that marker. html/template's escapers
	// print the same nil as an empty string. Lenient means blank, in
	// every part.
	if onMissing == MissingKeyZero {
		out = strings.ReplaceAll(out, "<no value>", "")
	}

	return out, nil
}

// escapingTemplate renders markup, with html/template's contextual
// escaping applied to every value it substitutes.
func escapingTemplate(src string, data map[string]any, onMissing string) (string, error) {
	t, err := parseEscaping(src, onMissing)
	if err != nil {
		return "", err
	}

	return execute(t, data)
}

// CheckText reports whether src is a template the subject or text
// part of a send can render: it parses, names only functions that
// exist, and asks for no padding past the printf limit. Checked when
// a template is saved, so a mistake is refused there rather than on
// every send that uses it.
func CheckText(src string) error {
	_, err := parsePlain(src, MissingKeyZero)

	return err
}

// CheckHTML is CheckText for the body. html/template decides the
// escaping context of every action only when the template first runs,
// so the check executes it once against no data. Only an escaping
// error counts: a failure that depends on the data, an index out of
// range, is the send's to report.
func CheckHTML(src string) error {
	t, err := parseEscaping(src, MissingKeyZero)
	if err != nil {
		return err
	}

	if _, err := execute(t, nil); err != nil {
		if he, ok := errors.AsType[*htmltmpl.Error](err); ok {
			return he
		}
	}

	return nil
}

// MaxOutputBytes bounds what one template may render to. Four times
// the largest source a template may be, which no honest message
// approaches.
//
// A bound on the SOURCE is not a bound on the OUTPUT: a kilobyte of
// nested range actions over a few thousand-element arrays expands to
// gigabytes, and Go's own maxExecDepth stops recursion, not breadth.
// Unbounded, the buffer grows until the process dies, from a request
// the lowest template role can make - preview renders synchronously
// and needs no send.
const MaxOutputBytes = 4 * 1024 * 1024

// ErrOutputTooLarge is the render refusing past MaxOutputBytes.
var ErrOutputTooLarge = errors.New("rendered output exceeds the 4 MiB limit")

// limitWriter is a bytes.Buffer that refuses to grow past
// MaxOutputBytes. The template engine returns a writer's error
// unwrapped, so the caller sees ErrOutputTooLarge itself.
type limitWriter struct {
	buf bytes.Buffer
}

func (w *limitWriter) Write(p []byte) (int, error) {
	if w.buf.Len()+len(p) > MaxOutputBytes {
		return 0, ErrOutputTooLarge
	}

	return w.buf.Write(p)
}

func execute(t runnable, data map[string]any) (string, error) {
	var out limitWriter
	if err := t.Execute(&out, data); err != nil {
		if errors.Is(err, ErrOutputTooLarge) || errors.Is(err, ErrTooManyIterations) || errors.Is(err, ErrTooMuchText) {
			return "", err
		}

		return "", fmt.Errorf("template execute error: %w", err)
	}

	return out.buf.String(), nil
}

// InlineCSS folds a stylesheet into the markup as element attributes.
//
// Mail clients strip style blocks - Gmail's web client does, Outlook
// does - so a stylesheet that stays a block is a stylesheet that does
// nothing. premailer resolves the rules against the document and writes
// them onto the elements they matched.
//
// A failure returns the document with the block still in it. That is a
// message styled for the clients that DO read a block rather than no
// message at all, and this runs on the send path where refusing costs
// somebody their mail.
func InlineCSS(html, css string) string {
	styled := withStyleBlock(html, css)
	if inlineWork(html, css) > MaxInlineWork {
		return styled
	}

	opts := premailer.NewOptions()

	// The classes stay. premailer would strip them once their rules are
	// inlined, and they are what the tracking stripper and anyone
	// reading the source have to go on.
	opts.RemoveClasses = false

	prem, err := premailer.NewPremailerFromString(styled, opts)
	if err != nil {
		return styled
	}

	inlined, err := prem.Transform()
	if err != nil {
		return styled
	}

	return inlined
}

// MaxInlineWork bounds how much inlining one message may ask for,
// counted as selectors plus declarations times tags. premailer matches
// every selector against the whole document and merges every
// declaration into every element it matched, so its time grows with
// that product and has no bound of its own: a few hundred kilobytes of
// both ran for half a minute, on a preview anyone with read access can
// call. A real message is under a tenth of this. Past it the style
// block is kept as it is, the same answer as a stylesheet that fails to
// inline.
const MaxInlineWork = 4_000_000

// inlineWork estimates premailer's cost for one document. Each selector
// in a comma list is matched on its own, so the commas count: one rule
// listing thousands of selectors is thousands of matches. A comma inside
// a declaration (a font list) is counted too, which only overestimates.
func inlineWork(html, css string) int64 {
	units := strings.Count(css, "{") + strings.Count(css, ",") + strings.Count(css, ":")

	return int64(units) * int64(strings.Count(html, "<"))
}

// withStyleBlock puts the stylesheet where a browser would look for it.
//
// A template body is not always a whole document - it is frequently a
// fragment with no head and no body tag at all - so the insertion point
// is whichever of these the markup actually has, in the order a real
// document would nest them.
func withStyleBlock(html, css string) string {
	block := "<style>\n" + css + "\n</style>"

	at, ok := styleInsertionPoint(html)
	if !ok {
		return block + "\n" + html
	}

	return html[:at] + block + "\n" + html[at:]
}

// styleInsertionPoint answers the offset the block goes at, or false
// when the markup offers nowhere sensible.
//
// Matched case-insensitively against the markup itself, never a lowered
// copy: lowering changes the length of some letters (U+0130 shrinks,
// U+023A grows), so an offset into the copy lands inside a tag of the
// original or past its end.
func styleInsertionPoint(html string) (int, bool) {
	if at := headEnd.FindStringIndex(html); at != nil {
		return at[0], true
	}

	// Just inside <body>, past whatever attributes it carries. An
	// unterminated tag means the markup is broken enough that guessing
	// an offset inside it would be worse than prepending.
	if at := bodyStart.FindStringIndex(html); at != nil {
		if end := strings.Index(html[at[0]:], ">"); end != -1 {
			return at[0] + end + 1, true
		}

		return 0, false
	}

	if at := bodyEnd.FindStringIndex(html); at != nil {
		return at[0], true
	}

	return 0, false
}

// The tags styleInsertionPoint looks for.
var (
	headEnd   = regexp.MustCompile(`(?i)</head>`)
	bodyStart = regexp.MustCompile(`(?i)<body`)
	bodyEnd   = regexp.MustCompile(`(?i)</body>`)
)
