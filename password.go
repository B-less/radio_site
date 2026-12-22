package main

import (
	"crypto/pbkdf2"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"strconv"
	"strings"

	"golang.org/x/crypto/bcrypt"
)

const djangoPrefix = "pbkdf2_sha256$"

func hashPassword(password string) (string, error) {
	hash, err := bcrypt.GenerateFromPassword([]byte(password), bcrypt.DefaultCost)
	return string(hash), err
}

// checkPassword accepts our bcrypt hashes and those imported from Django,
// which look like pbkdf2_sha256$iterations$salt$hash.
func checkPassword(hash, password string) bool {
	rest, ok := strings.CutPrefix(hash, djangoPrefix)
	if !ok {
		return bcrypt.CompareHashAndPassword([]byte(hash), []byte(password)) == nil
	}
	parts := strings.Split(rest, "$")
	if len(parts) != 3 {
		return false
	}
	iterations, err := strconv.Atoi(parts[0])
	if err != nil || iterations < 1 {
		return false
	}
	want, err := base64.StdEncoding.DecodeString(parts[2])
	if err != nil || len(want) != sha256.Size {
		return false
	}
	got, err := pbkdf2.Key(sha256.New, password, []byte(parts[1]), iterations, sha256.Size)
	return err == nil && subtle.ConstantTimeCompare(got, want) == 1
}
