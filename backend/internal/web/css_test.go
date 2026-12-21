package web

import (
	"fmt"
	"os"
	"regexp"
	"sort"
	"strings"
	"testing"
)

// The CSS rules from PLANNING.md §4.0, checked without npm or stylelint:
//
//   - tokens.css holds only custom properties (in :root and in the dark
//     theme's :root); it is the only file with literal values.
//   - app.css uses only var(--…) and plain keywords: no colors, no numbers
//     other than 0 and 100%, no strings other than "" (for content).
//   - every var(--x) used is defined in tokens.css; unused ones are reported.
//   - every color variable has a dark-theme value.
//   - custom property names are camelCase.
//   - neither file loads anything (no @import, url() or @font-face).

// cssRule is one "selector { declarations }" block.
type cssRule struct {
	selector     string
	atRule       string // the enclosing @media line, if any
	declarations []cssDeclaration
}

// cssDeclaration is one "property: value".
type cssDeclaration struct {
	property string
	value    string
}

var cssComment *regexp.Regexp = regexp.MustCompile(`(?s)/\*.*?\*/`)

// parseCSS splits a stylesheet into rules. It understands one level of
// @media nesting, which is all these files use.
func parseCSS(t *testing.T, name string, source string) []cssRule {
	t.Helper()
	var text string = cssComment.ReplaceAllString(source, "")
	var rules []cssRule
	var parseBlock func(text string, atRule string)
	parseBlock = func(text string, atRule string) {
		for {
			text = strings.TrimSpace(text)
			if text == "" {
				return
			}
			var open int = strings.Index(text, "{")
			if open < 0 {
				t.Fatalf("%s: text outside a rule: %q", name, text)
			}
			var selector string = strings.TrimSpace(text[:open])
			var depth int = 0
			var closeIndex int = -1
			for index := open; index < len(text); index++ {
				if text[index] == '{' {
					depth++
				} else if text[index] == '}' {
					depth--
					if depth == 0 {
						closeIndex = index
						break
					}
				}
			}
			if closeIndex < 0 {
				t.Fatalf("%s: unclosed block after %q", name, selector)
			}
			var body string = text[open+1 : closeIndex]
			text = text[closeIndex+1:]
			if strings.HasPrefix(selector, "@media") {
				if atRule != "" {
					t.Fatalf("%s: nested @media is not supported", name)
				}
				parseBlock(body, selector)
				continue
			}
			if strings.HasPrefix(selector, "@") {
				t.Errorf("%s: at-rule %q is not allowed", name, selector)
				continue
			}
			var rule cssRule = cssRule{selector: selector, atRule: atRule}
			for _, part := range strings.Split(body, ";") {
				part = strings.TrimSpace(part)
				if part == "" {
					continue
				}
				var colon int = strings.Index(part, ":")
				if colon < 0 {
					t.Errorf("%s: %q: declaration without a colon: %q", name, selector, part)
					continue
				}
				rule.declarations = append(rule.declarations, cssDeclaration{
					property: strings.TrimSpace(part[:colon]),
					value:    strings.TrimSpace(part[colon+1:]),
				})
			}
			rules = append(rules, rule)
		}
	}
	parseBlock(text, "")
	return rules
}

func readStatic(t *testing.T, name string) string {
	t.Helper()
	var content []byte
	var err error
	content, err = os.ReadFile("static/" + name) // #nosec G304 -- test reads its own fixed files
	if err != nil {
		t.Fatal(err)
	}
	return string(content)
}

var (
	customPropertyName *regexp.Regexp = regexp.MustCompile(`^--[a-z][a-zA-Z0-9]*$`)
	varReference       *regexp.Regexp = regexp.MustCompile(`var\(\s*(--[A-Za-z0-9_-]+)\s*[,)]`)
	varCall            *regexp.Regexp = regexp.MustCompile(`var\(\s*--[A-Za-z0-9]+\s*\)`)
	colorFunction      *regexp.Regexp = regexp.MustCompile(`(?i)\b(rgba?|hsla?|hwb|lab|lch|oklab|oklch|color|color-mix)\(`)
	hexColor           *regexp.Regexp = regexp.MustCompile(`#[0-9a-fA-F]{3,8}\b`)
	number             *regexp.Regexp = regexp.MustCompile(`[+-]?(\d*\.)?\d+[a-zA-Z%]*`)
	stringLiteral      *regexp.Regexp = regexp.MustCompile(`"[^"]*"|'[^']*'`)
	identifier         *regexp.Regexp = regexp.MustCompile(`[a-zA-Z-]+`)
	mediaQuery         *regexp.Regexp = regexp.MustCompile(`^@media \((max|min)-width: \d+px\)$`)
)

// allowedNumbers are the only numbers app.css may contain.
var allowedNumbers map[string]bool = map[string]bool{"0": true, "100%": true}

// namedColors is every CSS color keyword (CSS Color Module Level 4),
// plus "transparent". currentColor is allowed: it refers to a value, it
// isn't one.
var namedColors map[string]bool = func() map[string]bool {
	var names []string = strings.Fields(`aliceblue antiquewhite aqua aquamarine azure beige bisque black
	blanchedalmond blue blueviolet brown burlywood cadetblue chartreuse chocolate coral cornflowerblue
	cornsilk crimson cyan darkblue darkcyan darkgoldenrod darkgray darkgreen darkgrey darkkhaki
	darkmagenta darkolivegreen darkorange darkorchid darkred darksalmon darkseagreen darkslateblue
	darkslategray darkslategrey darkturquoise darkviolet deeppink deepskyblue dimgray dimgrey dodgerblue
	firebrick floralwhite forestgreen fuchsia gainsboro ghostwhite gold goldenrod gray green greenyellow
	grey honeydew hotpink indianred indigo ivory khaki lavender lavenderblush lawngreen lemonchiffon
	lightblue lightcoral lightcyan lightgoldenrodyellow lightgray lightgreen lightgrey lightpink
	lightsalmon lightseagreen lightskyblue lightslategray lightslategrey lightsteelblue lightyellow lime
	limegreen linen magenta maroon mediumaquamarine mediumblue mediumorchid mediumpurple mediumseagreen
	mediumslateblue mediumspringgreen mediumturquoise mediumvioletred midnightblue mintcream mistyrose
	moccasin navajowhite navy oldlace olive olivedrab orange orangered orchid palegoldenrod palegreen
	paleturquoise palevioletred papayawhip peachpuff peru pink plum powderblue purple rebeccapurple red
	rosybrown royalblue saddlebrown salmon sandybrown seagreen seashell sienna silver skyblue slateblue
	slategray slategrey snow springgreen steelblue tan teal thistle tomato turquoise violet wheat white
	whitesmoke yellow yellowgreen transparent`)
	var set map[string]bool = make(map[string]bool, len(names))
	for _, name := range names {
		set[name] = true
	}
	return set
}()

// tokenSets reads tokens.css: the light values, the dark overrides, and
// every name used inside token values.
func tokenSets(t *testing.T) (map[string]string, map[string]string, []string) {
	t.Helper()
	var source string = readStatic(t, "tokens.css")
	var light map[string]string = make(map[string]string)
	var dark map[string]string = make(map[string]string)
	var used []string
	for _, rule := range parseCSS(t, "tokens.css", source) {
		if rule.selector != ":root" {
			t.Errorf("tokens.css: only :root blocks are allowed, found %q", rule.selector)
			continue
		}
		var target map[string]string = light
		if rule.atRule != "" {
			if rule.atRule != "@media (prefers-color-scheme: dark)" {
				t.Errorf("tokens.css: unexpected %q", rule.atRule)
				continue
			}
			target = dark
		}
		for _, declaration := range rule.declarations {
			if !customPropertyName.MatchString(declaration.property) {
				t.Errorf("tokens.css: %q is not a camelCase custom property (--likeThis)", declaration.property)
				continue
			}
			var duplicate bool
			_, duplicate = target[declaration.property]
			if duplicate {
				t.Errorf("tokens.css: %s defined twice in the same block", declaration.property)
			}
			target[declaration.property] = declaration.value
			for _, match := range varReference.FindAllStringSubmatch(declaration.value, -1) {
				used = append(used, match[1])
			}
		}
	}
	return light, dark, used
}

func TestTokensFile(t *testing.T) {
	var light map[string]string
	var dark map[string]string
	var used []string
	light, dark, used = tokenSets(t)
	if len(light) == 0 {
		t.Fatal("tokens.css defines nothing")
	}
	for name := range dark {
		var known bool
		_, known = light[name]
		if !known {
			t.Errorf("dark theme sets %s, which the light theme doesn't define", name)
		}
		if !strings.HasPrefix(name, "--color") {
			t.Errorf("dark theme should only change colors, not %s", name)
		}
	}
	for name := range light {
		if strings.HasPrefix(name, "--color") {
			var overridden bool
			_, overridden = dark[name]
			if !overridden {
				t.Errorf("color %s has no dark-theme value", name)
			}
		}
	}
	for _, name := range used {
		var known bool
		_, known = light[name]
		if !known {
			t.Errorf("tokens.css uses undefined %s", name)
		}
	}
	var source string = readStatic(t, "tokens.css")
	checkNoExternalLoads(t, "tokens.css", source)
}

func TestAppCSSUsesOnlyVariables(t *testing.T) {
	var light map[string]string
	var tokenUses []string
	light, _, tokenUses = tokenSets(t)
	var source string = readStatic(t, "app.css")
	checkNoExternalLoads(t, "app.css", source)

	var usedNames map[string]bool = make(map[string]bool)
	for _, name := range tokenUses {
		usedNames[name] = true
	}
	for _, rule := range parseCSS(t, "app.css", source) {
		if rule.atRule != "" && !mediaQuery.MatchString(rule.atRule) {
			t.Errorf("app.css: only width breakpoints are allowed in @media, found %q", rule.atRule)
		}
		for _, declaration := range rule.declarations {
			var where string = fmt.Sprintf("app.css: %s { %s: %s }", rule.selector, declaration.property, declaration.value)
			if strings.HasPrefix(declaration.property, "--") {
				t.Errorf("%s: define variables in tokens.css, not app.css", where)
				continue
			}
			for _, match := range varReference.FindAllStringSubmatch(declaration.value, -1) {
				var name string = match[1]
				usedNames[name] = true
				var known bool
				_, known = light[name]
				if !known {
					t.Errorf("%s: %s is not defined in tokens.css", where, name)
				}
			}
			for _, problem := range literalProblems(declaration.value) {
				t.Errorf("%s: %s", where, problem)
			}
		}
	}

	var unused []string
	for name := range light {
		if !usedNames[name] {
			unused = append(unused, name)
		}
	}
	sort.Strings(unused)
	if len(unused) > 0 {
		// A warning, not a failure: tokens may be added before the page that uses them.
		t.Logf("warning: variables defined but never used: %s", strings.Join(unused, ", "))
	}
}

// literalProblems lists the literal values in one app.css declaration value.
func literalProblems(value string) []string {
	var problems []string
	if strings.Contains(value, "var(") && len(varCall.FindAllString(value, -1)) != strings.Count(value, "var(") {
		problems = append(problems, "var() fallbacks are not allowed (they are literal values)")
	}
	// Remove var(...) and the allowed empty string, then look for literals.
	var rest string = varCall.ReplaceAllString(value, " ")
	rest = strings.ReplaceAll(rest, `""`, " ")
	if stringLiteral.MatchString(rest) {
		problems = append(problems, "string literal (fonts and texts belong in tokens.css)")
	}
	if colorFunction.MatchString(rest) || hexColor.MatchString(rest) {
		problems = append(problems, "literal color")
	}
	for _, word := range identifier.FindAllString(rest, -1) {
		if namedColors[strings.ToLower(word)] {
			problems = append(problems, fmt.Sprintf("named color %q", word))
		}
	}
	for _, literal := range number.FindAllString(rest, -1) {
		if !allowedNumbers[literal] {
			problems = append(problems, fmt.Sprintf("literal value %q (use a variable)", literal))
		}
	}
	if strings.Contains(rest, "!important") {
		problems = append(problems, "!important is not allowed")
	}
	return problems
}

// checkNoExternalLoads makes sure a stylesheet loads nothing (privacy: no
// fonts, images or styles from other servers, and nothing the CSP would block).
func checkNoExternalLoads(t *testing.T, name string, source string) {
	t.Helper()
	var lower string = strings.ToLower(cssComment.ReplaceAllString(source, ""))
	for _, forbidden := range []string{"@import", "url(", "@font-face", "image-set(", "expression("} {
		if strings.Contains(lower, forbidden) {
			t.Errorf("%s: %q is not allowed", name, forbidden)
		}
	}
}

// TestCSSLintCatchesViolations makes sure the checks above really fire.
func TestCSSLintCatchesViolations(t *testing.T) {
	var bad []string = []string{
		"#fff", "red", "Black", "transparent", "rgb(0 0 0)", "4px", "1rem", "opacity 120ms", "10",
		`"Inter", sans-serif`, "1", "var(--colorText, #000)", "50%", "1.4", "var(--spaceM) !important",
	}
	for _, value := range bad {
		if len(literalProblems(value)) == 0 {
			t.Errorf("lint missed %q", value)
		}
	}
	var good []string = []string{"0 var(--spaceL)", "100%", "none", "currentColor", `""`, "var(--borderTable)", "auto", "0"}
	for _, value := range good {
		var problems []string = literalProblems(value)
		if len(problems) > 0 {
			t.Errorf("lint wrongly flags %q: %v", value, problems)
		}
	}
}
