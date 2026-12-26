// Package secret gets keys and tokens from somewhere other than the command
// line, which every user of the machine can read.
package secret

import (
	"errors"
	"flag"
	"fmt"
	"os"
	"strings"
)

// maxSecret only has to exceed any key somebody would type or generate.
const maxSecret = 4096

// ReadFile returns the secret in a file: everything but one final line break.
func ReadFile(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	s := strings.TrimSuffix(strings.TrimSuffix(string(data), "\n"), "\r")
	switch {
	case s == "":
		return "", fmt.Errorf("%s is empty", path)
	case len(s) > maxSecret:
		return "", fmt.Errorf("%s is too long for a key", path)
	case strings.ContainsAny(s, "\r\n"):
		return "", fmt.Errorf("%s holds more than one line", path)
	}
	return s, nil
}

// Flag is a secret that can be given directly, in a file, or in the environment.
type Flag struct {
	value *string
	env   string
	name  string
	file  string
}

// NewFlag defines -name (unless value is nil) and -name-file. The environment
// variable is used when neither is given.
func NewFlag(fs *flag.FlagSet, value *string, name, env, usage string) *Flag {
	f := &Flag{value: value, env: env, name: name}
	fs.StringVar(&f.file, name+"-file", "", usage+", read from this file (or set $"+env+")")
	return f
}

// Get resolves the secret once flags are parsed; "" when there is none.
func (f *Flag) Get() (string, error) {
	direct := f.value != nil && *f.value != ""
	switch {
	case direct && f.file != "":
		return "", fmt.Errorf("give -%s or -%s-file, not both", f.name, f.name)
	case direct:
		return *f.value, nil
	case f.file != "":
		s, err := ReadFile(f.file)
		if err != nil {
			return "", fmt.Errorf("-%s-file: %w", f.name, err)
		}
		return s, nil
	}
	return os.Getenv(f.env), nil
}

// Accept defines -psk-accept and -psk-accept-file, both repeatable, and returns
// what they, or else $REZOAGWE_PSK_ACCEPT, give.
func Accept(fs *flag.FlagSet) func() []string {
	var keys []string
	const usage = "another key to accept packets with while moving a cluster to a new one (repeatable)"
	fs.Func("psk-accept", usage, func(v string) error {
		if v == "" {
			// The empty key is public: accepting it would let anyone in.
			return errors.New("must not be empty")
		}
		keys = append(keys, v)
		return nil
	})
	fs.Func("psk-accept-file", usage+", read from this file (or set $REZOAGWE_PSK_ACCEPT)", func(path string) error {
		v, err := ReadFile(path)
		keys = append(keys, v)
		return err
	})
	return func() []string {
		if v := os.Getenv("REZOAGWE_PSK_ACCEPT"); len(keys) == 0 && v != "" {
			return []string{v}
		}
		return keys
	}
}
