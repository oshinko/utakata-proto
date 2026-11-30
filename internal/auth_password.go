package internal

import (
	"bufio"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"math/big"
	"strings"
	"unicode/utf8"
)

const generatedUploadPasswordLength = 20

// GenerateUploadPassword writes credentials for the uploader configuration.
func GenerateUploadPassword(args []string, input io.Reader, output io.Writer) error {
	if len(args) == 1 && args[0] == "--stdin" {
		line, err := bufio.NewReader(io.LimitReader(input, maxPasswordBytes+3)).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if strings.HasSuffix(line, "\n") {
			line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
		}
		if !utf8.ValidString(line) || utf8.RuneCountInString(line) < 15 || len(line) > maxPasswordBytes {
			return fmt.Errorf("password must be valid UTF-8 with at least 15 characters and at most %d bytes", maxPasswordBytes)
		}
		encoded, err := hashPassword(line)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(output, encoded)
		return err
	}
	if len(args) != 0 {
		return errors.New("usage: utakata hash-password [--stdin]")
	}
	password, err := randomUploadPassword()
	if err != nil {
		return err
	}
	encoded, err := hashPassword(password)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(output, "Password: %s\nHash: %s\n", password, encoded)
	return err
}

func randomUploadPassword() (string, error) {
	var password [generatedUploadPasswordLength]byte
	alphabetSize := big.NewInt(94)
	for {
		var upper, lower, digit, symbol bool
		for i := range password {
			n, err := rand.Int(rand.Reader, alphabetSize)
			if err != nil {
				return "", err
			}
			character := byte(n.Int64()) + '!'
			password[i] = character
			switch {
			case 'A' <= character && character <= 'Z':
				upper = true
			case 'a' <= character && character <= 'z':
				lower = true
			case '0' <= character && character <= '9':
				digit = true
			default:
				symbol = true
			}
		}
		if upper && lower && digit && symbol {
			return string(password[:]), nil
		}
	}
}
