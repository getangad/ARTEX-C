package claudecode

import "strings"

const redactedEmail = "[account email removed]"

// redactor removes the account's email address from what claude writes. Claude
// Code always tells the model that address and has no switch to stop it, while
// ARTEX passes the model's words on to tools and through them to test targets.
// It cannot recognize an address the model has encoded or split up.
type redactor struct {
	email string // lower case; empty = nothing to remove
	tail  string // held back: could be the start of the address
}

func newRedactor(email string) *redactor {
	return &redactor{email: strings.ToLower(strings.TrimSpace(email))}
}

// write returns the part of the text so far that is safe to pass on.
func (r *redactor) write(s string) string {
	if r.email == "" {
		return s
	}
	s = r.clean(r.tail + s)
	r.tail = ""
	low := asciiLower(s)
	for n := min(len(r.email)-1, len(s)); n > 0; n-- {
		if strings.HasSuffix(low, r.email[:n]) {
			r.tail = s[len(s)-n:]
			return s[:len(s)-n]
		}
	}
	return s
}

// flush returns what write held back.
func (r *redactor) flush() string {
	s := r.tail
	r.tail = ""
	return s
}

func (r *redactor) clean(s string) string {
	if r.email == "" {
		return s
	}
	for _, form := range []string{r.email, strings.ReplaceAll(r.email, "@", "%40"), strings.ReplaceAll(r.email, "@", `\u0040`)} {
		var b strings.Builder
		for {
			i := strings.Index(asciiLower(s), form)
			if i < 0 {
				break
			}
			b.WriteString(s[:i])
			b.WriteString(redactedEmail)
			s = s[i+len(form):]
		}
		b.WriteString(s)
		s = b.String()
	}
	return s
}

// asciiLower keeps every byte offset, unlike strings.ToLower.
func asciiLower(s string) string {
	b := []byte(s)
	for i, c := range b {
		if 'A' <= c && c <= 'Z' {
			b[i] = c + 'a' - 'A'
		}
	}
	return string(b)
}
