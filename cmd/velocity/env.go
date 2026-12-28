package main

import (
	"crypto/rand"
	"encoding/base64"
	"errors"
	"fmt"
	"strings"
	"unicode"
)

// newKey returns base64, standard with padding, of 32 random bytes: the
// form of APP_KEY.
func newKey() string {
	b := make([]byte, 32)
	rand.Read(b)

	return base64.StdEncoding.EncodeToString(b)
}

// dbName returns the Postgres database name for the app called name, never
// one of the databases every server comes with.
func dbName(name string) string {
	switch name {
	case "postgres", "template0", "template1":
		return name + "_app"
	}

	return strings.ReplaceAll(name, "-", "_")
}

// dbURL returns the DB_URL of the Postgres database an app's .env names.
func dbURL(database string) string {
	return "postgres://127.0.0.1:5432/" + database + "?sslmode=disable"
}

// appEnv returns the app's .env.example and .env from the template's
// example: name, a quoted value, as APP_NAME, and the settings the picked
// drivers need. Only .env gets a key.
func appEnv(example, name, database string, picks map[string]string) (string, string, error) {
	if _, ok := findEnv(example, "APP_KEY="); !ok {
		return "", "", errors.New(".env.example has no APP_KEY= line")
	}

	// Name the app and its database.
	text := setEnv(example, "APP_NAME", name, "")
	if picks["db"] == "postgres" {
		text = setEnv(text, "DB_URL", dbURL(database), "")
	}

	// Pick the drivers, with what each needs under it.
	text = setEnv(text, "CACHE_DRIVER", picks["cache"], "")
	if picks["cache"] == "redis" {
		text = setEnv(text, "CACHE_URL", "redis://127.0.0.1:6379/0", "CACHE_DRIVER")
	}

	text = setEnv(text, "STORAGE_DRIVER", picks["storage"], "")
	if picks["storage"] == "s3" {
		text = setEnv(text, "STORAGE_BUCKET", strings.ReplaceAll(database, "_", "-")+"-files", "STORAGE_DRIVER")
		text = setEnv(text, "STORAGE_REGION", "us-east-1", "STORAGE_BUCKET")
	}

	// An API has no sessions.
	if picks["session"] != "" {
		text = setEnv(text, "SESSION_DRIVER", picks["session"], "")
	}

	return text, setEnv(text, "APP_KEY", newKey(), ""), nil
}

// setEnv returns text with key set to value: on its own line, else on the
// line that has it as a comment, else on a new line under after's, else at
// the end.
func setEnv(text, key, value, after string) string {
	lines := strings.SplitAfter(strings.TrimRight(text, "\n")+"\n", "\n")
	for _, prefix := range []string{key + "=", "# " + key + "="} {
		if i, ok := findEnv(text, prefix); ok {
			lines[i] = key + "=" + value + "\n"
			return strings.Join(lines, "")
		}
	}

	i, ok := findEnv(text, after+"=")
	if after == "" || !ok {
		return strings.Join(lines, "") + key + "=" + value + "\n"
	}

	lines[i] += key + "=" + value + "\n"

	return strings.Join(lines, "")
}

// findEnv returns the index of the first line of text that starts with
// prefix.
func findEnv(text, prefix string) (int, bool) {
	i := 0
	for line := range strings.Lines(text) {
		if strings.HasPrefix(line, prefix) {
			return i, true
		}

		i++
	}

	return 0, false
}

// quoteEnv returns s as a quoted .env value. The framework reads quotes with
// no escapes, so it refuses a control character, which could start a new
// line, and an s with both kinds of quote.
func quoteEnv(s string) (string, error) {
	switch {
	case strings.ContainsFunc(s, unicode.IsControl):
		return "", fmt.Errorf("folder name %q has a control character", s)
	case !strings.Contains(s, `"`):
		return `"` + s + `"`, nil
	case !strings.Contains(s, "'"):
		return "'" + s + "'", nil
	}

	return "", fmt.Errorf("folder name %q has both kinds of quote", s)
}
