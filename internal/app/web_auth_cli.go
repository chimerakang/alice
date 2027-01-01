package app

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"unicode/utf8"

	"golang.org/x/crypto/bcrypt"
	"golang.org/x/term"
)

const (
	minPasswordRunes  = 10
	passwordHashCost  = 12
	hashPasswordUsage = "hash-password"
)

// hashPasswordCommand runs `alice hash-password`: it asks for the password on
// the terminal, without echo, and prints only its hash. The password is never
// an argument, so it stays out of the shell history and the process list.
func hashPasswordCommand(args []string) error {
	lang := cliLanguage()
	messages, err := newBundledI18nManager("zh-TW")
	if err != nil {
		return err
	}
	text := func(key string) string { return messages.GetMessage(lang, "web_auth."+key, nil) }
	if len(args) > 0 {
		return errors.New(text("no_arguments"))
	}
	fd := int(os.Stdin.Fd())
	if !term.IsTerminal(fd) {
		return errors.New(text("needs_terminal"))
	}
	read := func(prompt string) ([]byte, error) {
		fmt.Fprint(os.Stderr, prompt)
		defer fmt.Fprintln(os.Stderr)
		return term.ReadPassword(fd)
	}
	return hashPassword(read, os.Stdout, text)
}

func hashPassword(read func(prompt string) ([]byte, error), out io.Writer, text func(key string) string) error {
	first, err := read(text("prompt_password"))
	if err != nil {
		return err
	}
	switch {
	case utf8.RuneCount(first) < minPasswordRunes:
		return errors.New(text("password_too_short"))
	case len(first) > maxPasswordBytes:
		return errors.New(text("password_too_long"))
	}
	second, err := read(text("prompt_confirm"))
	if err != nil {
		return err
	}
	if string(first) != string(second) {
		return errors.New(text("password_mismatch"))
	}
	hash, err := bcrypt.GenerateFromPassword(first, passwordHashCost)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintln(out, string(hash))
	return err
}

// cliLanguage follows the shell's locale; Alice's default is zh-TW.
func cliLanguage() string {
	for _, name := range []string{"LC_ALL", "LC_MESSAGES", "LANG"} {
		if v := os.Getenv(name); v != "" {
			if strings.HasPrefix(strings.ToLower(v), "en") {
				return "en"
			}
			break
		}
	}
	return "zh-TW"
}
