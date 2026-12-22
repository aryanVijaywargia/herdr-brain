// Package secret finds text that looks like a secret, with a fixed list of known patterns.
// It cannot find every secret: only the supported pattern classes below.
//
// Nothing that this package returns holds the matched text. A Hit names its class and its
// byte range, so an M1 text write can refuse with the class name, and a later caller can
// remove the range before it stores the text.
package secret

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// class is one supported pattern class. The name is safe to print. Two entries can have the same
// name: they are two forms of one class.
type class struct {
	name string
	// re matches the text to remove. When re has groups, group 1 is that text, and the last
	// group is the value that ok checks.
	re *regexp.Regexp
	// ok is nil, or reports whether the value is a real one and not, for example, a placeholder.
	ok func(value string) bool
}

const (
	// quoted is a string in quotes that is not empty. The quotes can have a backslash, as in
	// JSON inside a shell string.
	quoted = `(?:"(?:\\.|[^"\\\n])+"|'[^'\n]+'|\\+"[^"\n]+")`
	// value is the value of a pair: a quoted string can have spaces.
	value = `(?:` + quoted + `\S*|\S+)`
	// passwordName is the name of a password, also with a prefix as in db_password.
	passwordName = `\b(?:[\w-]*(?:password|passwd|passphrase)|(?:\w*_)?pwd)`
	// keyName is the name of a key in lower or mixed case, also with a prefix.
	keyName = `[\w-]*(?:secret|token|(?:api|access|private|secret)[_-]?key|credentials?)`
	// args is the text between a command and one of its flags: it stays in the command, also over
	// a quoted ";" or "&" and over a "\" at the line end.
	args = `(?:"[^"\n]*"|'[^'\n]*'|\\\n|[^\n|;&"'])*?`
	// envWord is the secret-like word in an upper-case env name.
	envWord = `(?:SECRET|TOKEN|PASSWORD|PASSWD|API_?KEY|ACCESS_KEY|PRIVATE_KEY|CREDENTIALS?)`
)

// classes is the supported list. The prefixes are the public formats of each provider. The
// minimum lengths after a prefix are long enough that ordinary words do not match.
var classes = []class{
	{"github-token", regexp.MustCompile(`\bgh[pousr]_[A-Za-z0-9]{36,}|\bgithub_pat_[A-Za-z0-9_]{22,}`), nil},
	{"gitlab-token", regexp.MustCompile(`\bglpat-[A-Za-z0-9_-]{20,}`), nil},
	{"anthropic-api-key", regexp.MustCompile(`\bsk-ant-[A-Za-z0-9_-]{20,}`), nil},
	// sk- + one word + "-" covers sk-proj-, sk-svcacct-, sk-admin- and test or live forms such
	// as sk-test- (#392). An Anthropic key matches here too; Find returns both hits.
	{"openai-api-key", regexp.MustCompile(`\bsk-[A-Za-z0-9]+-[A-Za-z0-9_-]{20,}|\bsk-[A-Za-z0-9]{32,}`), nil},
	{"aws-access-key-id", regexp.MustCompile(`\b(?:AKIA|ASIA)[0-9A-Z]{16}\b`), nil},
	{"google-api-key", regexp.MustCompile(`\bAIza[0-9A-Za-z_-]{35}`), nil},
	{"slack-token", regexp.MustCompile(`\bxox[abposr]-[A-Za-z0-9-]{10,}`), nil},
	{"stripe-key", regexp.MustCompile(`\b(?:sk|rk)_(?:live|test)_[A-Za-z0-9]{16,}`), nil},
	{"npm-token", regexp.MustCompile(`\bnpm_[A-Za-z0-9]{36,}`), nil},
	// A block with no END line runs to the end of the text, so a cut block still matches.
	{"private-key", regexp.MustCompile(`(?s)-----BEGIN [A-Z ]*PRIVATE KEY-----.*?(?:-----END [A-Z ]*PRIVATE KEY-----|\z)`), nil},
	{"password-pair", regexp.MustCompile(`(?i)` + passwordName + `\s*[:=]\s*` + value), nil},
	// A quoted name, as in JSON. The value is a string or a number, so a schema does not match.
	{"password-pair", regexp.MustCompile(`(?i)(` + passwordName + `\\*["']\s*:\s*(` + quoted + `|\d+))`), literal},
	// A flag with a space before the value: --password x.
	{"password-pair", regexp.MustCompile(`(?i)(--(?:[\w-]+-)?(?:password|passwd|passphrase|pwd)[ \t]+(` + quoted + `|[^\s"'\x60-]\S*))`), flagValue},
	// The MySQL clients take the password in the same word as -p.
	{"password-pair", regexp.MustCompile(`\b(?:mysql|mariadb)[a-z-]*` + args + `\s(-p(` + quoted + `|[^\s"']\S*))`), literal},
	// sshpass takes the password after -p. Its options come first, so the -p of ssh does not match.
	{"password-pair", regexp.MustCompile(`\bsshpass[ \t]+(?:-v[ \t]+|-P[ \t]*\S+[ \t]+)*(-p[ \t]*(` + quoted + `|[^\s"']\S*))`), literal},
	// curl -u user:password. The letters before u are the curl flags that take no value.
	{"password-pair", regexp.MustCompile(`\bcurl` + args + `\s(?:-[fgikLnNOsSv]*[uU]|--(?:proxy-)?user)[ \t=]*("[^":\n]*:[^"\n]+"|'[^':\n]*:[^'\n]+'|[^\s"':]*:\S+)`), userPassword},
	{"url-password", regexp.MustCompile(`(?i)\b[a-z][a-z0-9+.-]*://[^\s/:@?#"'<>]*:([^\s/?#"']+)@`), literal},
	// An .env pair whose upper-case name has a secret-like word, at the line start or inside a
	// line, for example in a quoted command (#392).
	{"env-secret", regexp.MustCompile(`\b(?:export[ \t]+)?[A-Z0-9_]*` + envWord + `[A-Z0-9_]*[ \t]*=[ \t]*` + value), nil},
	// The same names in YAML or JSON. TOKENS is a count here, not a secret.
	{"env-secret", regexp.MustCompile(`(\b[A-Z0-9_]*` + envWord + `(?:_[A-Z0-9_]+)?(?:[ \t]*:[ \t]+|\\*["'][ \t]*:[ \t]*)(` + value + `))`), literal},
	// The same words in a lower-case or mixed-case name, or in a flag. Code uses these names for
	// variables and types, so the value must look like a key.
	{"token-pair", regexp.MustCompile(`(?i)((?:\b` + keyName + `\\*["']?\s*[:=]\s*|--` + keyName + `[ \t]+)\\*["']?([^\s"'\x60,;&\\]+))`), opaque},
}

// placeholder is a value that stands for a secret: a mark such as [secret] or <password>, stars,
// or a shell variable. A variable in single quotes is not one, because the shell keeps it as text.
var placeholder = regexp.MustCompile(`^\\*"?(?:(?:\[secret\])+|\[[A-Za-z]+\]|<[^<>]*>|\*+|\$[A-Za-z_][A-Za-z0-9_]*|\$[({].*)\\*(?:"\S*)?$`)

// literal reports whether v is a real value and not a placeholder.
func literal(v string) bool { return !placeholder.MatchString(v) }

// proseWords can follow the name of a flag in a sentence, as in "use --password to sign in".
var proseWords = []string{"a", "an", "and", "are", "as", "at", "by", "can", "does", "flag", "for", "from", "has",
	"if", "in", "instead", "into", "is", "it", "not", "on", "option", "or", "so", "that", "the", "then", "to", "was", "when", "with"}

// flagValue reports whether v, the word after a password flag, is a value.
func flagValue(v string) bool {
	return literal(v) && !slices.Contains(proseWords, strings.ToLower(strings.TrimRight(v, ".,;:!?)")))
}

var braceVar = regexp.MustCompile(`\$\{[^}]*\}`)

// userPassword reports whether v, a user:password value, has a real password.
func userPassword(v string) bool {
	if strings.HasPrefix(v, "'") {
		return true
	}
	// ${USER:-x} has a ":" of its own.
	_, password, ok := strings.Cut(braceVar.ReplaceAllString(strings.Trim(v, `"`), "$$V"), ":")
	return ok && literal(password)
}

var keyChars = regexp.MustCompile(`^[A-Za-z0-9_.~+/=%:-]{8,}$`)

// opaque reports whether v looks like a key: 8 or more key characters with a letter and a digit.
// A value with both "/" and "." is a file path or a URL.
func opaque(v string) bool {
	v = strings.TrimRight(v, ")]}.")
	return keyChars.MatchString(v) && strings.ContainsAny(v, "0123456789") &&
		strings.ContainsFunc(v, func(r rune) bool { return r|0x20 >= 'a' && r|0x20 <= 'z' }) &&
		(!strings.Contains(v, "/") || !strings.Contains(v, "."))
}

// Hit is one match of a supported pattern: text[Start:End] is the secret.
type Hit struct {
	Class      string
	Start, End int
}

// Find returns every hit in text, ordered by Start. Two classes can match the same bytes, for
// example PASSWORD=x is both an .env line and a password pair; Find returns both hits.
func Find(text string) []Hit {
	var hits []Hit
	for _, c := range classes {
		for _, m := range c.re.FindAllStringSubmatchIndex(text, -1) {
			if c.ok != nil && !c.ok(text[m[len(m)-2]:m[len(m)-1]]) {
				continue
			}
			if len(m) > 2 {
				m = m[2:]
			}
			hits = append(hits, Hit{Class: c.name, Start: m[0], End: m[1]})
		}
	}
	slices.SortStableFunc(hits, func(a, b Hit) int { return a.Start - b.Start })
	return hits
}

// Check returns an *Error when text has a hit. An M1 text write calls it and refuses the
// write on an error (E4-S1): Brain does not change the user's text without asking.
func Check(text string) error {
	hits := Find(text)
	if len(hits) == 0 {
		return nil
	}
	var names []string
	for _, h := range hits {
		if !slices.Contains(names, h.Class) {
			names = append(names, h.Class)
		}
	}
	return &Error{Classes: names}
}

// Error says that the text has a secret. It holds only the class names, never the matched
// text, so its message is safe to print and to log.
type Error struct {
	Classes []string
}

func (e *Error) Error() string {
	return fmt.Sprintf("the text looks like it has a secret (%s): remove it and try again",
		strings.Join(e.Classes, ", "))
}
