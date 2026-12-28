package main

import (
	"context"
	"fmt"
	"os"
	"strings"
)

// templates is what the address of each template repo starts with; the
// project type ends it. Tests put local repos in its place.
var templates = "https://github.com/velocitykode/velocity-template-"

// templateBranch is the branch new apps come from.
const templateBranch = "next"

// templateURL returns the address of the template repo of an API, or of an
// app with pages.
func templateURL(api bool) string {
	if api {
		return templates + "api"
	}

	return templates + "react"
}

// fetchTemplate downloads the last commit of the project type's template into
// a temporary bare repo and returns its folder, and a func that removes it.
// Nothing of the template is checked out or run: Install reads it there.
func fetchTemplate(ctx context.Context, opts options, std stdio) (string, func(), error) {
	dir, err := os.MkdirTemp("", "velocity-template-")
	if err != nil {
		return "", nil, err
	}

	remove := func() { _ = os.RemoveAll(dir) }

	// Make the repo, on the branch the commit goes to.
	if _, err := gitOut(dir, nil, "init", "--quiet", "--bare", "--template=", "--initial-branch=template"); err != nil {
		remove()
		return "", nil, fmt.Errorf("make a folder for the template: %w", err)
	}

	// Allow the address's own protocol alone, and never ask for a password.
	url := templateURL(opts.api)
	protocol, _, _ := strings.Cut(url, ":")
	s := step{
		title: "template",
		argv:  []string{"git", "-c", "core.hooksPath=/dev/null", "fetch", "--quiet", "--depth=1", "--no-tags", url, "refs/heads/" + templateBranch + ":refs/heads/template"},
		env:   append(gitEnv(), "GIT_ALLOW_PROTOCOL="+protocol, "GIT_TERMINAL_PROMPT=0", "SSH_ASKPASS="),
	}
	if _, err := runStep(ctx, dir, s, std); err != nil {
		remove()
		return "", nil, err
	}

	return dir, remove, nil
}
