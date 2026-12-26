package secret

import (
	"flag"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestWhereASecretComesFrom(t *testing.T) {
	file := func(content string) string {
		p := filepath.Join(t.TempDir(), "s")
		os.WriteFile(p, []byte(content), 0o600)
		return p
	}
	for _, c := range []struct {
		args []string
		env  string
		want string
		bad  bool
	}{
		{nil, "", "", false},
		{nil, "env", "env", false},
		{[]string{"-psk", "direct"}, "env", "direct", false},
		{[]string{"-psk-file", file("in file\r\n")}, "env", "in file", false},
		{[]string{"-psk-file", file(" spaces kept ")}, "", " spaces kept ", false},
		{[]string{"-psk-file", file("\n")}, "env", "", true},
		{[]string{"-psk-file", file("a\nb\n")}, "", "", true},
		{[]string{"-psk-file", "/does/not/exist"}, "env", "", true},
		{[]string{"-psk", "x", "-psk-file", file("y")}, "", "", true},
	} {
		t.Setenv("TEST_PSK", c.env)
		fs := flag.NewFlagSet("", flag.ContinueOnError)
		f := NewFlag(fs, fs.String("psk", "", ""), "psk", "TEST_PSK", "the key")
		if err := fs.Parse(c.args); err != nil {
			t.Fatal(err)
		}
		if got, err := f.Get(); got != c.want || (err != nil) != c.bad {
			t.Errorf("%v with %q in the environment: %q, %v", c.args, c.env, got, err)
		}
	}

	t.Setenv("REZOAGWE_PSK_ACCEPT", "env")
	fs := flag.NewFlagSet("", flag.ContinueOnError)
	get := Accept(fs)
	if got := get(); !slices.Equal(got, []string{"env"}) {
		t.Error(got)
	}
	fs.Parse([]string{"-psk-accept", "a", "-psk-accept-file", file("b\n")})
	if got := get(); !slices.Equal(got, []string{"a", "b"}) {
		t.Error(got)
	}
}
