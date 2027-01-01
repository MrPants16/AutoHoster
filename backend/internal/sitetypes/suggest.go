package sitetypes

import (
	"encoding/json"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// Suggestion is the type a repository's files point to.
type Suggestion struct {
	Type   Type
	Config Config
	Reason string // for the owner: what was found
}

// SuggestFiles are the files whose contents Suggest looks at.
var SuggestFiles []string = []string{"Dockerfile", "package.json", "requirements.txt"}

// exposePattern finds the port of a Dockerfile.
var exposePattern *regexp.Regexp = regexp.MustCompile(`(?mi)^\s*EXPOSE\s+(\d{1,5})(?:/tcp)?\s*$`)

// spaTools build a static site, with the folder they write to. Their "start"
// script is a development server, never the real site.
var spaTools [][2]string = [][2]string{
	{"vite", "dist"}, {"react-scripts", "build"}, {"@vue/cli-service", "dist"}, {"astro", "dist"}, {"gatsby", "public"}, {"parcel", "dist"},
}

// serverPackages run on a Node.js server even when a tool above is used too.
var serverPackages []string = []string{
	"next", "nuxt", "express", "fastify", "koa", "@nestjs/core", "@hapi/hapi", "hono", "@remix-run/node", "@sveltejs/kit", "@astrojs/node",
}

// Suggest picks a site type from a repository's file names and the contents
// of SuggestFiles (PLANNING.md §6.1). It only pre-fills the form: the owner
// decides. Settings are normalized, so odd names fall back to the defaults.
func Suggest(files []string, contents map[string]string) (Suggestion, bool) {
	var has = func(name string) bool { return slices.Contains(files, name) }
	var suggestion Suggestion
	var ok bool
	switch {
	case has("Dockerfile"):
		suggestion = suggestDockerfile(contents["Dockerfile"])
		ok = true
	case has("composer.json"), has("index.php"), has("public/index.php"):
		suggestion = suggestPHP(has)
		ok = true
	case has("requirements.txt"), has("manage.py"):
		suggestion = suggestPython(files, strings.ToLower(contents["requirements.txt"]))
		ok = true
	case has("package.json"):
		suggestion, ok = suggestNode(has, contents["package.json"])
	}
	if !ok {
		suggestion, ok = suggestStatic(has)
	}
	if !ok {
		return Suggestion{}, false
	}
	var normalized Config
	var errs FieldErrors
	normalized, errs = Normalize(suggestion.Type, suggestion.Config)
	if errs == nil {
		suggestion.Config = normalized
	} else if suggestion.Type != CustomDockerfile { // its port may be missing: the owner fills it in
		suggestion.Config = Defaults(suggestion.Type)
	}
	return suggestion, true
}

func suggestDockerfile(dockerfile string) Suggestion {
	var out Suggestion = Suggestion{Type: CustomDockerfile, Config: Config{DockerfilePath: "Dockerfile"}, Reason: "it has a Dockerfile"}
	var match []string = exposePattern.FindStringSubmatch(dockerfile)
	if match != nil {
		var port int
		port, _ = strconv.Atoi(match[1])
		if port >= MinPort && port <= MaxPort {
			out.Config.ContainerPort = port
			return out
		}
	}
	out.Reason += "; enter the port your app listens on"
	return out
}

func suggestPHP(has func(string) bool) Suggestion {
	var out Suggestion = Suggestion{Type: PHP, Config: Config{WebRoot: "public"}, Reason: "it has PHP files"}
	if has("index.php") && !has("public/index.php") {
		out.Config.WebRoot = "."
	}
	if has("composer.json") {
		out.Config.ComposerInstall = true
		out.Reason = "it has a composer.json"
	}
	if has("artisan") {
		out.Reason = "it is a Laravel app"
	}
	return out
}

func suggestPython(files []string, requirements string) Suggestion {
	var mentions = func(name string) bool {
		return regexp.MustCompile(`(?m)^\s*` + name + `\b`).MatchString(requirements)
	}
	if slices.Contains(files, "manage.py") || mentions("django") {
		var out Suggestion = Suggestion{Type: PythonGunicorn, Reason: "it is a Django app"}
		for _, file := range files {
			var module string
			var found bool
			module, found = strings.CutSuffix(file, "/wsgi.py")
			if found {
				out.Config.App = strings.ReplaceAll(module, "/", ".") + ".wsgi:application"
				break
			}
		}
		return out
	}
	var out Suggestion = Suggestion{Type: PythonGunicorn, Reason: "it has a requirements.txt"}
	if mentions("fastapi") || mentions("starlette") || mentions("uvicorn") {
		out = Suggestion{Type: PythonUvicorn, Reason: "requirements.txt lists FastAPI, Starlette or Uvicorn"}
	}
	for _, module := range []string{"wsgi", "asgi", "app", "main", "app.main"} {
		if slices.Contains(files, strings.ReplaceAll(module, ".", "/")+".py") {
			out.Config.App = module + ":app"
			break
		}
	}
	return out
}

func suggestNode(has func(string) bool, packageJSON string) (Suggestion, bool) {
	var parsed struct {
		Scripts         map[string]string `json:"scripts"`
		Dependencies    map[string]string `json:"dependencies"`
		DevDependencies map[string]string `json:"devDependencies"`
	}
	var err error = json.Unmarshal([]byte(packageJSON), &parsed)
	if err != nil {
		return Suggestion{}, false
	}
	var uses = func(name string) bool {
		var found bool
		_, found = parsed.Dependencies[name]
		if !found {
			_, found = parsed.DevDependencies[name]
		}
		return found
	}
	var config Config = Config{InstallCommand: "npm install"}
	switch {
	case has("package-lock.json"):
		config.InstallCommand = "npm ci"
	case has("yarn.lock"):
		config.InstallCommand = "yarn install --frozen-lockfile"
	}
	if parsed.Scripts["build"] != "" {
		config.BuildCommand = "npm run build"
	}
	if config.BuildCommand != "" && !slices.ContainsFunc(serverPackages, uses) {
		for _, tool := range spaTools {
			if uses(tool[0]) {
				config.OutputDir = tool[1]
				return Suggestion{Type: Static, Config: config, Reason: "package.json builds a static site with " + tool[0]}, true
			}
		}
	}
	if parsed.Scripts["start"] == "" {
		return Suggestion{}, false
	}
	return Suggestion{Type: NodeJS, Config: config, Reason: "package.json has a start script"}, true
}

func suggestStatic(has func(string) bool) (Suggestion, bool) {
	for _, folder := range []string{".", "public", "docs", "dist", "site", "www"} {
		var file string = folder + "/index.html"
		if folder == "." {
			file = "index.html"
		}
		if has(file) {
			return Suggestion{Type: Static, Config: Config{WebRoot: folder}, Reason: "it has " + file}, true
		}
	}
	return Suggestion{}, false
}
