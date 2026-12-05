package core

import (
	"errors"
	"net/url"
	"strings"
	"testing"
)

func TestRedactDBURL(t *testing.T) {
	t.Parallel()

	cases := map[string]string{
		"postgres://user:secret@db:5432/x":                                     "postgres://user:xxxxx@db:5432/x",
		`parse "postgres://user:p/ss@db:5432/x": invalid port ":p" after host`: `parse "postgres://user:xxxxx@db:5432/x": invalid port "xxxxx" after host`,
		"postgresql://u:a@b@c@host/db?sslmode=require":                         "postgresql://u:xxxxx@host/db?sslmode=require",
		"postgres://user@db/x":                                                 "postgres://user@db/x",
		"host=db user=u password=secret dbname=x":                              "host=db user=u password=xxxxx dbname=x",
		"host=db password='s e c' dbname=x":                                    "host=db password=xxxxx dbname=x",
		"no url here":                                                          "no url here",
		"a postgres://a:b@h/x and postgres://c:d@h/y in one error":             "a postgres://a:xxxxx@h/x and postgres://c:xxxxx@h/y in one error",
	}
	for in, want := range cases {
		if got := RedactDBURL(in); got != want {
			t.Errorf("RedactDBURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactDBError(t *testing.T) {
	t.Parallel()

	_, parseErr := url.Parse("postgres://user:p/ss@db:5432/x")
	if parseErr == nil {
		t.Fatal("expected a parse error")
	}
	red := RedactDBError(parseErr)
	if strings.Contains(red.Error(), "p/ss") || strings.Contains(red.Error(), `":p"`) {
		t.Fatalf("password survived: %v", red)
	}
	var ue *url.Error
	if !errors.As(red, &ue) {
		t.Fatal("errors.As lost the wrapped *url.Error")
	}
	if RedactDBError(nil) != nil {
		t.Fatal("nil must stay nil")
	}
	plain := errors.New("plain")
	if RedactDBError(plain) != plain {
		t.Fatal("an error without a URL must be returned as is")
	}
}

func TestSplitURLPassword(t *testing.T) {
	t.Parallel()

	u, pw, err := splitURLPassword("postgres://user:s%40cret@db:5432/x?sslmode=require")
	if err != nil {
		t.Fatal(err)
	}
	if pw != "s@cret" || strings.Contains(u, "cret") || !strings.HasPrefix(u, "postgres://user@db:5432/x") {
		t.Fatalf("got url %q password %q", u, pw)
	}
	u, pw, err = splitURLPassword("postgres://db/x")
	if err != nil || pw != "" || u != "postgres://db/x" {
		t.Fatalf("got %q %q %v", u, pw, err)
	}
	if _, _, err := splitURLPassword("postgres://user:p/ss@db:5432/x"); err == nil || strings.Contains(err.Error(), "p/ss") {
		t.Fatalf("expected a redacted error, got %v", err)
	}
}

func TestAllowCreateDatabase(t *testing.T) {
	for v, want := range map[string]bool{"": true, "true": true, "false": false, "0": false, "NO": false, " off ": false} {
		t.Setenv("PB_ALLOW_CREATE_DATABASE", v)
		if got := allowCreateDatabase(); got != want {
			t.Errorf("PB_ALLOW_CREATE_DATABASE=%q: got %v", v, got)
		}
	}
}

func TestPgQuoting(t *testing.T) {
	t.Parallel()

	if got := pgIdent(`a"b`); got != `"a""b"` {
		t.Errorf("pgIdent: %s", got)
	}
	if got := pgLiteral(`a'b`); got != `'a''b'` {
		t.Errorf("pgLiteral: %s", got)
	}
}
