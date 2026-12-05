package core

import "regexp"

// burrowDB: connection strings carry the database password, and url.Parse quotes the whole raw string in its
// error ("parse \"postgres://user:p/ss@host\": invalid port"). Everything that prints a connection string or an
// error built from one goes through RedactDBURL / RedactDBError first.

var (
	// scheme://user:password@ -> scheme://user:xxxxx@ (greedy up to the last '@' of the token, so a password
	// holding an unencoded '@' or '/' is still covered)
	urlPasswordRe = regexp.MustCompile(`([A-Za-z][A-Za-z0-9+.\-]*://[^:/@\s"']*:)[^\s"']*@`)
	// keyword form: password=secret or password='se cret'
	kwPasswordRe = regexp.MustCompile(`(?i)(password\s*=\s*)('(?:[^'\\]|\\.)*'|[^\s"']+)`)
	// url.Parse reports the text after the first ':' of a password with '/' as a port: `invalid port ":p" after host`
	invalidPortRe = regexp.MustCompile(`(invalid port )"[^"]*"`)
)

const redactedPassword = "xxxxx"

// RedactDBURL hides the password in any connection string (URL or keyword form) found in s.
func RedactDBURL(s string) string {
	s = urlPasswordRe.ReplaceAllString(s, "${1}"+redactedPassword+"@")
	s = kwPasswordRe.ReplaceAllString(s, "${1}"+redactedPassword)
	s = invalidPortRe.ReplaceAllString(s, `${1}"`+redactedPassword+`"`)
	return s
}

// RedactDBError returns err with any connection-string password removed from its message (nil stays nil).
func RedactDBError(err error) error {
	if err == nil {
		return nil
	}
	msg := err.Error()
	red := RedactDBURL(msg)
	if red == msg {
		return err
	}
	return &redactedError{msg: red, err: err}
}

type redactedError struct {
	msg string
	err error
}

func (e *redactedError) Error() string { return e.msg }

// Unwrap keeps errors.Is/As working; callers must not print the unwrapped error.
func (e *redactedError) Unwrap() error { return e.err }
