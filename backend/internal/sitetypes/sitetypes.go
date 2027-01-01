// Package sitetypes defines the site types of the "Site type" dropdown
// (PLANNING.md §6.1): their settings, the strict validation of those
// settings, and the Dockerfile generated for each type.
package sitetypes

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strings"

	"github.com/mrpants16/autohoster/backend/internal/sitefs"
)

// Type is a site type; the values match the sites.site_type column.
type Type string

// Site types.
const (
	Static           Type = "static"
	PythonGunicorn   Type = "python_gunicorn"
	PythonUvicorn    Type = "python_uvicorn"
	NodeJS           Type = "nodejs"
	PHP              Type = "php"
	CustomDockerfile Type = "custom_dockerfile"
	Compose          Type = "compose"
)

// Limits of the settings.
const (
	MaxCommandBytes int = 256
	MinWorkers      int = 1
	MaxWorkers      int = 32
	MinPort         int = 1
	MaxPort         int = 65535
)

// Definition describes one site type.
type Definition struct {
	Type      Type
	Label     string
	For       string
	Available bool // false: planned for a later phase, not offered yet
}

// definitions lists the types in dropdown order.
var definitions []Definition = []Definition{
	{Type: Static, Label: "Static site", For: "HTML / CSS / JS, built SPAs", Available: true},
	{Type: PythonGunicorn, Label: "Python — Gunicorn", For: "Flask, Django (WSGI)", Available: true},
	{Type: PythonUvicorn, Label: "Python — Uvicorn", For: "FastAPI, Starlette (ASGI)", Available: true},
	{Type: NodeJS, Label: "Node.js", For: "Express, Next.js, Nuxt, …", Available: true},
	{Type: CustomDockerfile, Label: "Custom Dockerfile", For: "Anything else", Available: true},
	{Type: PHP, Label: "PHP", For: "Plain PHP, Laravel", Available: true},
	{Type: Compose, Label: "Docker Compose", For: "Multi-container apps (Phase 4, admins only)", Available: false},
}

// Definitions returns every type, available or not, in dropdown order.
func Definitions() []Definition {
	return append([]Definition(nil), definitions...)
}

// Lookup returns the definition of t.
func Lookup(t Type) (Definition, bool) {
	for _, definition := range definitions {
		if definition.Type == t {
			return definition, true
		}
	}
	return Definition{}, false
}

// ErrUnknownType is returned for a type that doesn't exist or isn't
// available yet.
var ErrUnknownType error = errors.New("this site type is not available")

// Config holds the settings of every type; each type uses some fields.
// It is stored as JSON in sites.type_config.
type Config struct {
	PythonVersion    string `json:"pythonVersion,omitempty"`
	NodeVersion      string `json:"nodeVersion,omitempty"`
	RequirementsFile string `json:"requirementsFile,omitempty"`
	App              string `json:"app,omitempty"`
	Workers          int    `json:"workers,omitempty"`
	WebRoot          string `json:"webRoot,omitempty"`
	InstallCommand   string `json:"installCommand,omitempty"`
	BuildCommand     string `json:"buildCommand,omitempty"`
	OutputDir        string `json:"outputDir,omitempty"`
	StartCommand     string `json:"startCommand,omitempty"`
	DockerfilePath   string `json:"dockerfilePath,omitempty"`
	ContainerPort    int    `json:"containerPort,omitempty"`
	PHPVersion       string `json:"phpVersion,omitempty"`
	ComposerInstall  bool   `json:"composerInstall,omitempty"`
}

// FieldErrors maps a form field (the Config JSON name) to its error.
type FieldErrors map[string]string

// Defaults returns the default settings of t (PLANNING.md §6.1 table).
func Defaults(t Type) Config {
	switch t {
	case Static:
		return Config{WebRoot: ".", NodeVersion: DefaultNodeVersion, InstallCommand: "npm ci", OutputDir: "dist"}
	case PythonGunicorn:
		return Config{PythonVersion: DefaultPythonVersion, RequirementsFile: "requirements.txt", App: "app:app", Workers: 2}
	case PythonUvicorn:
		return Config{PythonVersion: DefaultPythonVersion, RequirementsFile: "requirements.txt", App: "main:app", Workers: 1}
	case NodeJS:
		return Config{NodeVersion: DefaultNodeVersion, InstallCommand: "npm ci", StartCommand: "npm start"}
	case PHP:
		return Config{PHPVersion: DefaultPHPVersion, WebRoot: "public"}
	case CustomDockerfile:
		return Config{DockerfilePath: "Dockerfile"}
	}
	return Config{}
}

// Patterns from PLANNING.md §6.1.
var (
	appPattern     *regexp.Regexp = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.]*:[A-Za-z_][A-Za-z0-9_]*$`)
	commandPattern *regexp.Regexp = regexp.MustCompile(`^[A-Za-z0-9 _./:=@+-]+$`)
)

// Normalize fills empty settings with the type's defaults, drops settings
// the type doesn't use and validates the rest. Settings end up inside a
// Dockerfile, so the rules are strict.
func Normalize(t Type, input Config) (Config, FieldErrors) {
	var definition Definition
	var ok bool
	definition, ok = Lookup(t)
	var errs FieldErrors = FieldErrors{}
	if !ok || !definition.Available {
		errs["siteType"] = ErrUnknownType.Error()
		return Config{}, errs
	}
	var defaults Config = Defaults(t)
	var out Config
	var pick = func(value string, fallback string) string {
		value = strings.TrimSpace(value)
		if value == "" {
			return fallback
		}
		return value
	}
	switch t {
	case Static:
		out.WebRoot = pick(input.WebRoot, defaults.WebRoot)
		out.BuildCommand = strings.TrimSpace(input.BuildCommand)
		if out.BuildCommand != "" {
			out.NodeVersion = pick(input.NodeVersion, defaults.NodeVersion)
			out.InstallCommand = pick(input.InstallCommand, defaults.InstallCommand)
			out.OutputDir = pick(input.OutputDir, defaults.OutputDir)
			checkVersion(errs, "nodeVersion", out.NodeVersion, nodeImages)
			checkCommand(errs, "installCommand", out.InstallCommand)
			checkCommand(errs, "buildCommand", out.BuildCommand)
			checkPath(errs, "outputDir", out.OutputDir, false)
		}
		checkPath(errs, "webRoot", out.WebRoot, true)
	case PythonGunicorn, PythonUvicorn:
		out.PythonVersion = pick(input.PythonVersion, defaults.PythonVersion)
		out.RequirementsFile = pick(input.RequirementsFile, defaults.RequirementsFile)
		out.App = pick(input.App, defaults.App)
		out.Workers = input.Workers
		if out.Workers == 0 {
			out.Workers = defaults.Workers
		}
		checkVersion(errs, "pythonVersion", out.PythonVersion, pythonImages)
		checkPath(errs, "requirementsFile", out.RequirementsFile, false)
		if !appPattern.MatchString(out.App) || len(out.App) > 200 {
			errs["app"] = "must look like module:variable, e.g. app:app or mysite.wsgi:application"
		}
		if out.Workers < MinWorkers || out.Workers > MaxWorkers {
			errs["workers"] = fmt.Sprintf("must be between %d and %d", MinWorkers, MaxWorkers)
		}
	case NodeJS:
		out.NodeVersion = pick(input.NodeVersion, defaults.NodeVersion)
		out.InstallCommand = pick(input.InstallCommand, defaults.InstallCommand)
		out.BuildCommand = strings.TrimSpace(input.BuildCommand)
		out.StartCommand = pick(input.StartCommand, defaults.StartCommand)
		checkVersion(errs, "nodeVersion", out.NodeVersion, nodeImages)
		checkCommand(errs, "installCommand", out.InstallCommand)
		if out.BuildCommand != "" {
			checkCommand(errs, "buildCommand", out.BuildCommand)
		}
		checkCommand(errs, "startCommand", out.StartCommand)
	case PHP:
		out.PHPVersion = pick(input.PHPVersion, defaults.PHPVersion)
		out.WebRoot = pick(input.WebRoot, defaults.WebRoot)
		out.ComposerInstall = input.ComposerInstall
		checkVersion(errs, "phpVersion", out.PHPVersion, phpImages)
		checkPath(errs, "webRoot", out.WebRoot, true)
	case CustomDockerfile:
		out.DockerfilePath = pick(input.DockerfilePath, defaults.DockerfilePath)
		out.ContainerPort = input.ContainerPort
		checkPath(errs, "dockerfilePath", out.DockerfilePath, false)
		if out.ContainerPort < MinPort || out.ContainerPort > MaxPort {
			errs["containerPort"] = "enter the port your app listens on inside the container (the EXPOSE line of your Dockerfile)"
		}
	}
	if len(errs) > 0 {
		return out, errs
	}
	return out, nil
}

// Parse reads a stored type_config and normalizes it.
func Parse(t Type, raw []byte) (Config, error) {
	var config Config
	if len(bytes.TrimSpace(raw)) > 0 {
		var decoder *json.Decoder = json.NewDecoder(bytes.NewReader(raw))
		decoder.DisallowUnknownFields()
		var err error = decoder.Decode(&config)
		if err != nil {
			return Config{}, fmt.Errorf("site settings: %w", err)
		}
	}
	var errs FieldErrors
	config, errs = Normalize(t, config)
	if errs != nil {
		return Config{}, fmt.Errorf("site settings are not valid: %v", map[string]string(errs))
	}
	return config, nil
}

// Encode returns the JSON stored in sites.type_config.
func Encode(config Config) []byte {
	var encoded []byte
	encoded, _ = json.Marshal(config)
	return encoded
}

// checkVersion accepts only versions of the fixed list.
func checkVersion(errs FieldErrors, field string, version string, images []BaseImage) {
	for _, image := range images {
		if image.Version == version {
			return
		}
	}
	errs[field] = "choose a version from the list"
}

// checkCommand applies the command rules (PLANNING.md §6.1).
func checkCommand(errs FieldErrors, field string, command string) {
	switch {
	case len(command) > MaxCommandBytes:
		errs[field] = fmt.Sprintf("must be at most %d characters", MaxCommandBytes)
	case !commandPattern.MatchString(command):
		errs[field] = "may only use letters, digits, spaces and _ . / : = @ + - (no quotes, ;, &, |, $ or backticks); use Custom Dockerfile for more"
	case strings.HasPrefix(strings.Fields(command)[0], "-"):
		errs[field] = "must start with a program name"
	}
}

// checkPath applies the upload path rules (§9.9); "." is allowed where the
// whole folder is meant.
func checkPath(errs FieldErrors, field string, path string, allowDot bool) {
	if allowDot && path == "." {
		return
	}
	var err error = sitefs.ValidatePath(strings.TrimSuffix(path, "/"))
	if err != nil {
		errs[field] = "must be a path inside the site folder, e.g. public or app/requirements.txt"
	}
}

// execForm turns a validated command into Dockerfile exec form:
// ["npm","run","build"]. JSON encoding means no value can start another
// instruction or reach a shell.
func execForm(command string) string {
	var encoded []byte
	encoded, _ = json.Marshal(strings.Fields(command))
	return string(encoded)
}
