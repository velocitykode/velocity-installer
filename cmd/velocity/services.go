package main

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/velocitykode/prism"
)

// framework is the framework's main module.
const framework = "go.vel.build/velocity"

// driver is one driver a service offers.
type driver struct {
	// name is what the prompt, the flag and the .env value call it.
	name string
	// pkg is the package drivers.go blank imports for it.
	pkg string
	// module is the framework module that holds pkg, when it is not the
	// framework's main one.
	module string
}

// service is a framework service whose driver velocity new asks for.
type service struct {
	// name is the service and its flag, such as db for --db.
	name string
	// question is the prompt, or "" for a service that is not asked about:
	// it gets its first driver unless a flag names another.
	question string
	// drivers are its choices, the first one the suggestion.
	drivers []driver
	// pages is set for a service only an app with pages uses.
	pages bool
}

// names returns the names of s's drivers, in order.
func (s service) names() []string {
	names := make([]string, len(s.drivers))
	for i, d := range s.drivers {
		names[i] = d.name
	}

	return names
}

// driver returns s's driver called name, or an error that lists the choices.
func (s service) driver(name string) (driver, error) {
	i := slices.IndexFunc(s.drivers, func(d driver) bool { return d.name == name })
	if i < 0 {
		return driver{}, fmt.Errorf("no %s driver %q: pick one of %s", s.name, name, strings.Join(s.names(), ", "))
	}

	return s.drivers[i], nil
}

// services lists every service with a choice of driver, in prompt order.
var services = []service{
	{
		name:     "db",
		question: "Database",
		drivers: []driver{
			{name: "sqlite", pkg: framework + "/db/sqlite", module: framework + "/db/sqlite"},
			{name: "postgres", pkg: framework + "/db/postgres", module: framework + "/db/postgres"},
		},
	},
	{
		name:     "cache",
		question: "Cache",
		drivers: []driver{
			{name: "memory", pkg: framework + "/cache/memory"},
			{name: "redis", pkg: framework + "/cache/redis"},
		},
	},
	{
		name: "storage",
		drivers: []driver{
			{name: "local", pkg: framework + "/storage/local"},
			{name: "s3", pkg: framework + "/storage/s3", module: framework + "/storage/s3"},
		},
	},
	{
		name:  "session",
		pages: true,
		drivers: []driver{
			{name: "cookie", pkg: framework + "/session/cookie"},
			{name: "file", pkg: framework + "/session/file"},
		},
	},
}

// servicesOf returns the services of an API, or of an app with pages.
func servicesOf(api bool) []service {
	return slices.DeleteFunc(slices.Clone(services), func(s service) bool { return api && s.pages })
}

// rateLimit is the one rate limit driver; velocity new does not ask for it.
var rateLimit = driver{name: "memory", pkg: framework + "/ratelimit/memory"}

// resolve returns the driver picks names for each service, in service order,
// then the rate limit driver, which an API's template does not use. Every
// service must have one.
func resolve(picks map[string]string, api bool) ([]driver, error) {
	var picked []driver
	for _, s := range servicesOf(api) {
		d, err := s.driver(picks[s.name])
		if err != nil {
			return nil, err
		}

		picked = append(picked, d)
	}

	if api {
		return picked, nil
	}

	return append(picked, rateLimit), nil
}

// summary lists the picked drivers, such as "db sqlite, cache memory".
func summary(picks map[string]string, api bool) string {
	list := servicesOf(api)
	parts := make([]string, len(list))
	for i, s := range list {
		parts[i] = s.name + " " + picks[s.name]
	}

	return strings.Join(parts, ", ")
}

// The answers to the project type question, the default first.
const (
	fullStack = "Full stack (React)"
	apiOnly   = "API only (no frontend)"
)

// askType asks for the project type when no flag said it. Without a terminal
// to ask on it takes React and says so.
func askType(ctx context.Context, opts *options, std stdio) error {
	switch {
	case opts.typed:
		return nil
	case ctx.Err() != nil:
		// A signal from before the question has nothing on the screen yet.
		return context.Cause(ctx)
	}

	const question = "Project type"
	picked, err := std.ui.Select(ctx, question, []string{fullStack, apiOnly})
	switch {
	case errors.Is(err, prism.ErrNoTerminal):
		picked = fullStack
		std.ui.Info(question, picked+", the default: no terminal to ask on. --api picks the other.")
	case err != nil:
		return shownError{err}
	}

	// Name it for a rerun.
	opts.api = picked == apiOnly
	name := "--react"
	if opts.api {
		name = "--api"
	}

	opts.args = append(opts.args, name)

	return nil
}

// askDrivers asks for the driver of each service opts has none for. Without
// a terminal to ask on it takes the first and says so.
func askDrivers(ctx context.Context, opts *options, std stdio) error {
	for _, s := range servicesOf(opts.api) {
		if opts.drivers[s.name] != "" {
			continue
		}

		choices := s.names()
		if s.question == "" {
			opts.drivers[s.name] = choices[0]
			continue
		}

		// A signal from before the question has nothing on the screen yet.
		if ctx.Err() != nil {
			return context.Cause(ctx)
		}

		picked, err := std.ui.Select(ctx, s.question, choices)
		switch {
		case errors.Is(err, prism.ErrNoTerminal):
			picked = choices[0]
			std.ui.Info(s.question, picked+", the default: no terminal to ask on. --"+s.name+" picks another.")
		case err != nil:
			return shownError{err}
		}

		opts.drivers[s.name] = picked
		opts.args = append(opts.args, "--"+s.name, picked)
	}

	return nil
}
