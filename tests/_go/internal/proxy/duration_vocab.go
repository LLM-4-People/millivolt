package proxy

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/LLM-4-People/millivolt/internal/config"
	"github.com/LLM-4-People/millivolt/internal/mcp"
	"github.com/LLM-4-People/millivolt/internal/metrics"
)

// The dashboard's duration dropdowns offer fixed token sets (chrome_lists.js
// PAUSE_DURS/DEBUG_DURS/LIMIT_WINDOWS and chrome_menus.js FILTER_AGES). These
// pins read the module that owns each menu (the TestDashCfgSeedsMatchDefault
// precedent) and assert
// every token the menu actually offers is accepted by the Go owner of its
// surface, so the menu can never widen to a duration the server would
// reject - adding 45m to a menu without the server accepting it reddens
// here, on the exact source a deploy would ship:
//   - pause/debug hold durations go through the pauseDurations allowlist
//     (shared by HandlePause and HandleDebug), checked through the real
//     handlers;
//   - throttle request/token windows go through parseLimitWindow;
//   - the Clear/Logs age filter's tokens must be canonical Go duration
//     spellings (config.FormatDuration round-trips them) because the client
//     parses them with the Go duration grammar before sending before_ms.

// chromeMenuSource locates the repository root from this file's
// compile-time source path (the same self-location rule the web test suite
// applies; test overlays keep the physical path, so the walk finds the
// root's go.mod) and reads one dashboard chrome module from it. A stripped
// source view (for example a -trimpath build) cannot verify the menu tokens
// and fails here instead of skipping green.
func chromeMenuSource(t *testing.T, name string) []byte {
	t.Helper()
	_, file, _, ok := runtime.Caller(0)
	if !ok || file == "" {
		t.Fatalf("cannot locate own source path (source paths stripped, e.g. -trimpath): dashboard menu tokens cannot be verified")
	}
	dir := filepath.Dir(file)
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			b, err := os.ReadFile(filepath.Join(dir, "internal", "web", "static", "js", name))
			if err != nil {
				t.Fatalf("read %s: %v", name, err)
			}
			return b
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatalf("no go.mod above %s: dashboard menu tokens cannot be verified without the repository source view", file)
		}
		dir = parent
	}
}

// menuDeclStatementErr extracts one `const NAME = ...;` statement's text.
// The cut at the first ";\n" stays the extraction boundary, and it is LOUD:
// every real menu statement closes its last pair literal or call
// before that semicolon, so a cut that leaves any other trailing character
// truncated the statement (a `//` comment carrying a semicolon at
// end-of-line, or a ";\n" inside a backtick template literal) and fails
// here by name instead of silently dropping tokens. The residual blind spot
// is only that raw cut: covering it fully would need a real JS parser - out
// of scope for source pins.
func menuDeclStatementErr(src []byte, name string) (string, error) {
	decl := "const " + name + " = "
	start := strings.Index(string(src), decl)
	if start < 0 {
		return "", fmt.Errorf("menu source missing const %s", name)
	}
	rest := string(src[start:])
	end := strings.Index(rest, ";\n")
	if end < 0 {
		return "", fmt.Errorf("menu source %s statement is not terminated", name)
	}
	stmt := rest[:end]
	trimmed := strings.TrimRight(stmt, " \t\r\n")
	last := byte(0)
	if trimmed != "" {
		last = trimmed[len(trimmed)-1]
	}
	if last != ']' && last != ')' {
		return "", fmt.Errorf("menu source %s statement truncated at the first %q cut (comment or template literal carrying it?): %q", name, ";\n", stmt)
	}
	return stmt, nil
}

// menuDeclStatement is the test-facing wrapper around menuDeclStatementErr:
// any extraction failure is a loud test failure, never a silently narrowed
// statement (the menuDurationTokens wrapper's rule).
func menuDeclStatement(t *testing.T, src []byte, name string) string {
	t.Helper()
	stmt, err := menuDeclStatementErr(src, name)
	if err != nil {
		t.Fatal(err)
	}
	return stmt
}

// stripJSComments removes `//` line comments and `/* */` block comments from
// a menu statement before token scanning, writing one space per comment (a
// comment is a token separator in JS; tokens cannot fuse). String literals
// are skipped with the same scanner the token pass uses, so a delimiter
// inside a comment can never phantom-pair with a later token's delimiter,
// and a comment marker inside a label stays data. An unterminated block
// comment is a loud error - the extractor never guesses at a truncated
// statement.
func stripJSComments(stmt string) (string, error) {
	var b strings.Builder
	for i := 0; i < len(stmt); {
		c := stmt[i]
		if isJSStringDelimiter(c) {
			_, after, ok := scanJSString(stmt, i)
			if !ok {
				return "", fmt.Errorf("unterminated string literal at offset %d in: %s", i, stmt)
			}
			b.WriteString(stmt[i:after])
			i = after
			continue
		}
		if c == '/' && i+1 < len(stmt) && stmt[i+1] == '/' {
			if j := strings.IndexByte(stmt[i:], '\n'); j >= 0 {
				b.WriteByte(' ')
				i += j + 1
			} else {
				i = len(stmt)
			}
			continue
		}
		if c == '/' && i+1 < len(stmt) && stmt[i+1] == '*' {
			j := strings.Index(stmt[i:], "*/")
			if j < 0 {
				return "", fmt.Errorf("unterminated block comment at offset %d in: %s", i, stmt)
			}
			b.WriteByte(' ')
			i += j + 2
			continue
		}
		b.WriteByte(c)
		i++
	}
	return b.String(), nil
}

// isJSStringDelimiter reports whether c opens a JS string literal the menu
// statements can use: '...', "..." or `...` (a style widening to backticks
// must keep its tokens pinned, not let them slip past the acceptance checks).
func isJSStringDelimiter(c byte) bool {
	return c == '\'' || c == '"' || c == '`'
}

// scanJSString scans one JS string literal starting at the delimiter s[i].
// It returns the literal's raw content (source bytes between the delimiters,
// escape sequences kept verbatim - unescaping is not the extractor's job;
// tokens carrying escapes simply fail the acceptance surfaces loudly) and the
// index just past the closing delimiter. ok is false when the literal never
// terminates; callers fail loudly rather than guess at a truncated token.
func scanJSString(s string, i int) (content string, next int, ok bool) {
	q := s[i]
	var b strings.Builder
	for j := i + 1; j < len(s); j++ {
		c := s[j]
		if c == '\\' && j+1 < len(s) {
			b.WriteByte(c)
			b.WriteByte(s[j+1])
			j++
			continue
		}
		if c == q {
			return b.String(), j + 1, true
		}
		b.WriteByte(c)
	}
	return "", 0, false
}

// scanParenGroup scans a parenthesized group starting at s[i] == '(', skipping
// string literals so quotes and unbalanced ')' inside tokens cannot cut the
// group short. It returns the group's inner text and the index just past its
// matching ')'.
func scanParenGroup(s string, i int) (inner string, next int, err error) {
	depth := 0
	for j := i; j < len(s); j++ {
		c := s[j]
		if isJSStringDelimiter(c) {
			_, after, ok := scanJSString(s, j)
			if !ok {
				return "", 0, fmt.Errorf("unterminated string literal at offset %d in: %s", j, s)
			}
			j = after - 1
			continue
		}
		if c == '(' {
			depth++
			continue
		}
		if c == ')' {
			depth--
			if depth == 0 {
				return s[i+1 : j], j + 1, nil
			}
		}
	}
	return "", 0, fmt.Errorf("unterminated parenthesized group at offset %d in: %s", i, s)
}

// scanBracketGroup scans from just past a pair literal's first element through
// the pair's closing ']', skipping string literals so labels containing
// brackets or quotes cannot end the pair early.
func scanBracketGroup(s string, i int) (next int, err error) {
	depth := 0
	for j := i; j < len(s); j++ {
		c := s[j]
		if isJSStringDelimiter(c) {
			_, after, ok := scanJSString(s, j)
			if !ok {
				return 0, fmt.Errorf("unterminated string literal at offset %d in: %s", j, s)
			}
			j = after - 1
			continue
		}
		if c == '[' {
			depth++
			continue
		}
		if c == ']' {
			if depth == 0 {
				return j + 1, nil
			}
			depth--
		}
	}
	return 0, fmt.Errorf("unterminated pair literal at offset %d in: %s", i, s)
}

// menuDurationTokensErr collects every duration token a menu statement
// offers: the first element of each ['token', 'label'] pair literal plus
// every string literal inside a durationPairs(...) call, in statement order
// with duplicates collapsed. The whole statement is scanned by the escape-,
// quote- and bracket-aware primitives above, so a widened quote style, a
// backtick literal, an embedded quote or a paren inside a token either
// extracts exactly or reports an error - nothing truncates silently.
func menuDurationTokensErr(stmt string) ([]string, error) {
	stmt, err := stripJSComments(stmt)
	if err != nil {
		return nil, err
	}
	seen := map[string]bool{}
	var toks []string
	add := func(tok string) {
		if !seen[tok] {
			seen[tok] = true
			toks = append(toks, tok)
		}
	}
	skipSpace := func(s string, i int) int {
		for i < len(s) && (s[i] == ' ' || s[i] == '\t' || s[i] == '\n' || s[i] == '\r') {
			i++
		}
		return i
	}
	collect := func(s string) error {
		for i := 0; i < len(s); {
			if isJSStringDelimiter(s[i]) {
				content, next, ok := scanJSString(s, i)
				if !ok {
					return fmt.Errorf("unterminated string literal at offset %d in: %s", i, s)
				}
				add(content)
				i = next
				continue
			}
			i++
		}
		return nil
	}
	i := 0
	for i < len(stmt) {
		if strings.HasPrefix(stmt[i:], "durationPairs") {
			j := skipSpace(stmt, i+len("durationPairs"))
			if j < len(stmt) && stmt[j] == '(' {
				args, after, err := scanParenGroup(stmt, j)
				if err != nil {
					return nil, err
				}
				if err := collect(args); err != nil {
					return nil, err
				}
				i = after
				continue
			}
		}
		if stmt[i] == '[' {
			k := skipSpace(stmt, i+1)
			if k < len(stmt) && isJSStringDelimiter(stmt[k]) {
				content, after, ok := scanJSString(stmt, k)
				if !ok {
					return nil, fmt.Errorf("unterminated string literal at offset %d in: %s", k, stmt)
				}
				add(content)
				next, err := scanBracketGroup(stmt, after)
				if err != nil {
					return nil, err
				}
				i = next
				continue
			}
		}
		i++
	}
	if len(toks) == 0 {
		return nil, fmt.Errorf("no duration tokens found in: %s", stmt)
	}
	return toks, nil
}

// menuDurationTokens is the test-facing wrapper around menuDurationTokensErr:
// any extraction failure is a loud test failure, never a silently narrowed
// token set. An empty statement fails loudly.
func menuDurationTokens(t *testing.T, stmt string) []string {
	t.Helper()
	toks, err := menuDurationTokensErr(stmt)
	if err != nil {
		t.Fatal(err)
	}
	return toks
}

// quoteJSON renders a duration token (or the empty string) as a JSON string.
func quoteJSON(tok string) string {
	if tok == "" {
		return `""`
	}
	return `"` + tok + `"`
}

// TestMenuDurationTokensAcceptEitherQuoteStyle pins the extractor's
// robustness: single- and double-quoted spellings of the same statement
// must extract identical token lists, an embedded or escaped quote must not
// truncate its token into plausible fragments, backtick template literals
// extract exactly (a style widening stays pinned), and a paren inside a
// quoted token cannot cut the durationPairs group short. Malformed input
// fails loudly instead of extracting a truncated token.
// TestCaptureDurationOptionsMatchPauseAllowlist pins the MCP capture
// vocabulary to the proxy's pauseDurations allowlist. The two surfaces accept
// the same explicit session durations (empty means until stopped); a value
// added to one list alone would let an MCP caller request a hold the HTTP
// owner rejects, or leave a newly accepted HTTP duration unreachable from MCP.
func TestCaptureDurationOptionsMatchPauseAllowlist(t *testing.T) {
	var want []string
	for token := range pauseDurations {
		if token != "" {
			want = append(want, token)
		}
	}
	got := strings.Split(mcp.CaptureDurationOptions, ", ")
	slices.Sort(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		t.Fatalf("mcp.CaptureDurationOptions = %v, want the proxy pauseDurations allowlist %v", got, want)
	}
}

func TestMenuDurationTokensAcceptEitherQuoteStyle(t *testing.T) {
	single := "const X = [['', 'I resume'], durationPairs('15m', '1 hour')];"
	double := `const X = [["", "I resume"], durationPairs("15m", "1 hour")];`
	rows := []struct {
		name string
		stmt string
		want []string
	}{
		{"single", single, []string{"", "15m", "1 hour"}},
		{"double", double, []string{"", "15m", "1 hour"}},
		{"embedded quote", `const X = durationPairs("15m", "worker's hour");`, []string{"15m", "worker's hour"}},
		{"escaped quote", "const X = durationPairs('15m', 'it\\'s an hour');", []string{"15m", `it\'s an hour`}},
		{"backticks", "const X = durationPairs(`15m`, `1 hour`);", []string{"15m", "1 hour"}},
		{"paren token", `const X = durationPairs('15m', '1 hour (and change)');`, []string{"15m", "1 hour (and change)"}},
		{"unbalanced paren token", `const X = durationPairs('15m', 'half ) hour');`, []string{"15m", "half ) hour"}},
		{"line comment skipped, not paired", "const X = durationPairs('15m', // it's a whole hour\n'1h');", []string{"15m", "1h"}},
		{"block comment skipped, not paired", `const X = durationPairs('15m', /* it's */ '1 hour');`, []string{"15m", "1 hour"}},
	}
	for _, row := range rows {
		got := menuDurationTokens(t, row.stmt)
		if !reflect.DeepEqual(got, row.want) {
			t.Errorf("%s: extracted %v, want %v", row.name, got, row.want)
		}
	}
	for _, bad := range []struct{ name, stmt string }{
		{"unterminated literal", `const X = durationPairs('15m', 'oops);`},
		{"unterminated group", `const X = durationPairs('15m', '1 hour'`},
		{"unterminated block comment", `const X = durationPairs('15m'/* never closes, '1 hour');`},
	} {
		if _, err := menuDurationTokensErr(bad.stmt); err == nil {
			t.Errorf("%s: extraction succeeded, want a loud failure", bad.name)
		}
	}
}

// TestMenuDeclStatementCutIsLoud pins the first ";\n" cut's shape check: the
// four real statements all close their last pair or call before that
// semicolon, so a statement a comment (or anything else) truncates fails by
// name instead of silently dropping its tokens with every acceptance pin
// green.
func TestMenuDeclStatementCutIsLoud(t *testing.T) {
	// (a) a `//` comment carrying ";" at end-of-line inside the statement
	// cuts it short; the truncated text fails the ]/)-shape check loudly.
	truncated := []byte("const X = durationPairs('15m',\n  // thirty;\n  '30m');\n")
	if _, err := menuDeclStatementErr(truncated, "X"); err == nil {
		t.Error("comment-semicolon truncation extracted, want a loud failure")
	}
	// Complete statements ending in `]` or `)` still extract exactly.
	for _, tc := range []struct{ name, src, want string }{
		{"pair list", "const X = [['', 'I resume']];\nnext();\n", "const X = [['', 'I resume']]"},
		{"call tail", "const X = [['a']].concat(P.slice(1));\n", "const X = [['a']].concat(P.slice(1))"},
	} {
		got, err := menuDeclStatementErr([]byte(tc.src), "X")
		if err != nil || got != tc.want {
			t.Errorf("%s: extracted (%q, %v), want %q", tc.name, got, err, tc.want)
		}
	}
}

// TestOperatorDurationTokensAreServerAccepted posts every PAUSE_DURS token
// through the real pause and debug handlers. The console uses one duration
// vocabulary for holds and captures, so both surfaces are exercised by the
// same list; a second list would need its own acceptance rows.
func TestOperatorDurationTokensAreServerAccepted(t *testing.T) {
	js := chromeMenuSource(t, "chrome_lists.js")
	toks := menuDurationTokens(t, menuDeclStatement(t, js, "PAUSE_DURS"))
	for _, tok := range toks {
		p := newStoredTestProxy(t, metrics.Noop{})
		body := `{"paused":true,"clients":["client-a"],"duration":` + quoteJSON(tok) + `}`
		rec := httptest.NewRecorder()
		p.HandlePause(rec, httptest.NewRequest(http.MethodPost, "/admin/pause", strings.NewReader(body)))
		if rec.Code != 200 {
			t.Errorf("pause duration %q = %d %s, want 200", tok, rec.Code, rec.Body.Bytes())
			continue
		}
		p.removePause(pauseJSON(t, rec)["holds"].([]any)[0].(map[string]any)["id"].(string), time.Time{})

		body = `{"enabled":true,"clients":["client-a"],"duration":` + quoteJSON(tok) + `}`
		rec = httptest.NewRecorder()
		p.HandleDebug(rec, httptest.NewRequest(http.MethodPost, "/admin/debug", strings.NewReader(body)))
		if rec.Code != 200 {
			t.Errorf("debug duration %q = %d %s, want 200", tok, rec.Code, rec.Body.Bytes())
		}
	}
	// A token outside the vocabulary is denied (deny by default): the
	// shared allowlist, not ParseDuration, decides.
	p := New(proxyTestConfig(), metrics.Noop{})
	rec := httptest.NewRecorder()
	p.HandlePause(rec, httptest.NewRequest(http.MethodPost, "/admin/pause",
		strings.NewReader(`{"paused":true,"clients":["client-a"],"duration":"30s"}`)))
	if rec.Code != http.StatusBadRequest {
		t.Errorf("pause duration 30s = %d, want 400 (not on the menu, not accepted)", rec.Code)
	}
}

// TestLimitWindowMenuTokensAreServerAccepted parses every LIMIT_WINDOWS
// token through the limits owner and every LIMIT_RAMPS token through
// parseRampDuration; LIMIT_RAMPS must keep deriving its ramp vocabulary from
// LIMIT_WINDOWS, so a menu window outside the server's accepted range (or a
// ramp token that is not an off spelling or an accepted window) reddens.
func TestLimitWindowMenuTokensAreServerAccepted(t *testing.T) {
	js := chromeMenuSource(t, "chrome_lists.js")
	toks := menuDurationTokens(t, menuDeclStatement(t, js, "LIMIT_WINDOWS"))
	if len(toks) == 0 {
		t.Fatal("LIMIT_WINDOWS offers no tokens")
	}
	for _, tok := range toks {
		d, err := parseLimitWindow(tok)
		if err != nil {
			t.Errorf("parseLimitWindow(%q): %v, want the Limits menu token accepted", tok, err)
			continue
		}
		if d < minLimitWindow || d > maxLimitWindow {
			t.Errorf("parseLimitWindow(%q) = %v, outside the accepted range", tok, d)
		}
	}
	// Out-of-range windows stay denied: the menu's largest token is 24h, the
	// server's upper bound is the same 24h, and anything beyond is rejected.
	for _, tok := range []string{"25h", "0s", "500ms"} {
		if _, err := parseLimitWindow(tok); err == nil {
			t.Errorf("parseLimitWindow(%q) accepted, want rejected (outside the window range)", tok)
		}
	}

	// The ramp picker is the same window vocabulary plus its off token. Pin
	// that derivation so a separate ramp list cannot drift from the parser.
	// The limit composer owns the picker (operator_limits.js); the console
	// shell no longer carries any section markup of its own.
	//
	// The pin names the derivation, not a call spelling. A control's name now
	// comes from the OC_CHOICES row it renders, so asserting the old string
	// argument would fail on a rename that changed nothing about the tokens -
	// which is exactly what happened when the choice registry landed. What
	// matters is that one owner builds both window pickers from LIMIT_WINDOWS.
	limits := string(chromeMenuSource(t, "operator_limits.js"))
	if !strings.Contains(limits, "const values = (withOff ? [''] : []).concat(LIMIT_WINDOWS.map(([v]) => v))") ||
		!strings.Contains(limits, "ocChoiceSelect(choice, values, current,") {
		t.Fatal("ramp picker no longer derives its tokens from LIMIT_WINDOWS through ocWindowSelect; give any own token its own acceptance rows")
	}
	for _, tok := range append([]string{""}, toks...) {
		d, err := parseRampDuration(tok)
		if err != nil {
			t.Errorf("parseRampDuration(%q): %v, want the ramp picker token accepted", tok, err)
			continue
		}
		if d != 0 && (d < minLimitWindow || d > maxLimitWindow) {
			t.Errorf("parseRampDuration(%q) = %v, outside the accepted range", tok, d)
		}
	}
}

// TestFilterAgeMenuTokensAreCanonicalGoDurations round-trips every FILTER_AGES
// token through ParseDuration and FormatDuration: the client parses the age
// with the Go duration grammar before sending before_ms, and a token that
// is not a canonical spelling (or parses to nothing) would silently widen
// or no-op the confirmed deletion preview.
func TestFilterAgeMenuTokensAreCanonicalGoDurations(t *testing.T) {
	toks := menuDurationTokens(t, menuDeclStatement(t, chromeMenuSource(t, "chrome_menus.js"), "FILTER_AGES"))
	ages := 0
	for _, tok := range toks {
		if tok == "" {
			continue // the empty pair is "no age filter", not a duration
		}
		ages++
		d, err := time.ParseDuration(tok)
		if err != nil {
			t.Errorf("time.ParseDuration(%q): %v, want a Go duration literal", tok, err)
			continue
		}
		if got := config.FormatDuration(d); got != tok {
			t.Errorf("FormatDuration(%q) = %q, want the same canonical spelling", tok, got)
		}
	}
	if ages == 0 {
		t.Fatal("FILTER_AGES offers no age tokens")
	}
}
