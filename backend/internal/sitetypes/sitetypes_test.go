package sitetypes

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestDefaultsAreValid(t *testing.T) {
	for _, definition := range Definitions() {
		if !definition.Available {
			var errs FieldErrors
			_, errs = Normalize(definition.Type, Config{})
			if errs["siteType"] == "" {
				t.Errorf("%s is not available but was accepted", definition.Type)
			}
			continue
		}
		var config Config = Defaults(definition.Type)
		if definition.Type == CustomDockerfile {
			config.ContainerPort = 8080
		}
		var errs FieldErrors
		_, errs = Normalize(definition.Type, config)
		if errs != nil {
			t.Errorf("%s defaults: %v", definition.Type, errs)
		}
	}
}

func TestNormalizeRejectsInjection(t *testing.T) {
	type rejectCase struct {
		siteType Type
		config   Config
		field    string
	}
	var cases []rejectCase = []rejectCase{
		{NodeJS, Config{StartCommand: "npm start\nRUN curl evil"}, "startCommand"},
		{NodeJS, Config{StartCommand: "npm start; rm -rf /"}, "startCommand"},
		{NodeJS, Config{InstallCommand: "npm ci && curl x"}, "installCommand"},
		{NodeJS, Config{BuildCommand: "npm run $(id)"}, "buildCommand"},
		{NodeJS, Config{BuildCommand: "echo `id`"}, "buildCommand"},
		{NodeJS, Config{StartCommand: `node "a"`}, "startCommand"},
		{NodeJS, Config{StartCommand: "-c x"}, "startCommand"},
		{NodeJS, Config{StartCommand: strings.Repeat("a", MaxCommandBytes+1)}, "startCommand"},
		{NodeJS, Config{NodeVersion: "latest"}, "nodeVersion"},
		{PythonGunicorn, Config{App: "app:app --reload"}, "app"},
		{PythonGunicorn, Config{App: "os.system('x'):y"}, "app"},
		{PythonGunicorn, Config{App: "app"}, "app"},
		{PythonGunicorn, Config{Workers: 33}, "workers"},
		{PythonGunicorn, Config{Workers: -1}, "workers"},
		{PythonGunicorn, Config{PythonVersion: "2.7"}, "pythonVersion"},
		{PythonUvicorn, Config{RequirementsFile: "../other-site/requirements.txt"}, "requirementsFile"},
		{PythonUvicorn, Config{RequirementsFile: "/etc/passwd"}, "requirementsFile"},
		{Static, Config{WebRoot: "public\"]\nRUN x"}, "webRoot"},
		{Static, Config{WebRoot: ".."}, "webRoot"},
		{Static, Config{WebRoot: ".autohoster-nginx.conf"}, "webRoot"},
		{Static, Config{BuildCommand: "npm run build", OutputDir: "../x"}, "outputDir"},
		{CustomDockerfile, Config{DockerfilePath: "../Dockerfile", ContainerPort: 80}, "dockerfilePath"},
		{CustomDockerfile, Config{ContainerPort: 0}, "containerPort"},
		{CustomDockerfile, Config{ContainerPort: 70000}, "containerPort"},
	}
	for _, testCase := range cases {
		var errs FieldErrors
		_, errs = Normalize(testCase.siteType, testCase.config)
		if errs[testCase.field] == "" {
			t.Errorf("%s %+v: no error for %s (%v)", testCase.siteType, testCase.config, testCase.field, errs)
		}
	}
}

func TestNormalizeDropsUnusedSettings(t *testing.T) {
	var config Config
	var errs FieldErrors
	config, errs = Normalize(Static, Config{App: "a:b", StartCommand: "x", NodeVersion: "22"})
	if errs != nil || config.App != "" || config.StartCommand != "" || config.NodeVersion != "" {
		t.Errorf("static kept settings of other types: %+v %v", config, errs)
	}
}

func TestParseRefusesUnknownFields(t *testing.T) {
	var err error
	_, err = Parse(NodeJS, []byte(`{"startCommand":"npm start","privileged":true}`))
	if err == nil {
		t.Error("unknown field accepted")
	}
	var config Config
	config, err = Parse(NodeJS, []byte(`{}`))
	if err != nil || config.StartCommand != "npm start" {
		t.Errorf("empty settings: %+v %v", config, err)
	}
	config, err = Parse(PythonGunicorn, Encode(Config{App: "mysite.wsgi:application", Workers: 4}))
	if err != nil || config.App != "mysite.wsgi:application" || config.Workers != 4 {
		t.Errorf("round trip: %+v %v", config, err)
	}
}

// instructions returns the Dockerfile instructions (first word of each
// non-comment line).
func instructions(dockerfile string) []string {
	var out []string
	for _, line := range strings.Split(dockerfile, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		out = append(out, strings.Fields(line)[0])
	}
	return out
}

func TestGeneratedDockerfiles(t *testing.T) {
	type planCase struct {
		siteType Type
		config   Config
		want     []string // substrings
		steps    string   // instruction sequence
	}
	var cases []planCase = []planCase{
		{Static, Config{}, []string{`COPY ["site/", "/usr/share/nginx/html/"]`, "nginx-unprivileged:stable-alpine@sha256:", "USER 101:101"},
			"FROM COPY COPY USER EXPOSE ENTRYPOINT"},
		{Static, Config{WebRoot: "public"}, []string{`COPY ["site/public/", "/usr/share/nginx/html/"]`}, "FROM COPY COPY USER EXPOSE ENTRYPOINT"},
		{Static, Config{BuildCommand: "npm run build", OutputDir: "build"}, []string{`RUN ["npm","run","build"]`, `RUN ["npm","ci"]`, `COPY --from=build ["/src/build/", "/usr/share/nginx/html/"]`, "node:24-slim@sha256:"},
			"FROM ENV WORKDIR COPY RUN RUN FROM COPY COPY USER EXPOSE ENTRYPOINT"},
		{PythonGunicorn, Config{App: "mysite.wsgi:application", Workers: 3, PythonVersion: "3.12"}, []string{`"--workers", "3"`, `"mysite.wsgi:application"]`, "python:3.12-slim@sha256:", "USER 10001:10001", `COPY ["site/requirements.txt", "/tmp/requirements.txt"]`},
			"FROM ENV WORKDIR COPY RUN RUN COPY USER EXPOSE CMD"},
		{PythonUvicorn, Config{RequirementsFile: "api/requirements.txt"}, []string{`CMD ["uvicorn", "main:app"`, `COPY ["site/api/requirements.txt"`},
			"FROM ENV WORKDIR COPY RUN RUN COPY USER EXPOSE CMD"},
		{NodeJS, Config{BuildCommand: "npm run build", StartCommand: "node server.js --port=3000"}, []string{`CMD ["node","server.js","--port=3000"]`, `RUN ["npm","run","build"]`, "PORT=3000"},
			"FROM ENV WORKDIR COPY RUN RUN ENV USER EXPOSE CMD"},
		{PHP, Config{}, []string{"php:8.5-apache@sha256:", `"/app/public", "/var/www/html"]`, "USER 10001:10001", `COPY ["site/", "/app/"]`},
			"FROM RUN RUN RUN COPY COPY COPY COPY WORKDIR COPY RUN RUN ENV USER EXPOSE CMD"},
		{PHP, Config{PHPVersion: "8.3", WebRoot: ".", ComposerInstall: true}, []string{"php:8.3-apache@sha256:", "composer:2@sha256:", `"/app", "/var/www/html"]`, `COPY --from=vendor ["/app/", "/app/"]`},
			"FROM ENV WORKDIR COPY RUN FROM RUN RUN RUN COPY COPY COPY COPY WORKDIR COPY RUN RUN ENV USER EXPOSE CMD"},
		{NodeJS, Config{}, []string{`CMD ["npm","start"]`}, "FROM ENV WORKDIR COPY RUN ENV USER EXPOSE CMD"},
	}
	for _, testCase := range cases {
		var plan BuildPlan
		var err error
		plan, err = Plan(testCase.siteType, testCase.config)
		if err != nil {
			t.Fatalf("%s: %v", testCase.siteType, err)
		}
		if plan.Dockerfile != GeneratedDockerfile || plan.SitePrefix != "site" || string(plan.Extra[GeneratedDockerfile]) != plan.Generated {
			t.Errorf("%s: plan %+v", testCase.siteType, plan)
		}
		for _, want := range testCase.want {
			if !strings.Contains(plan.Generated, want) {
				t.Errorf("%s: missing %q in\n%s", testCase.siteType, want, plan.Generated)
			}
		}
		var steps string = strings.Join(instructions(plan.Generated), " ")
		if steps != testCase.steps {
			t.Errorf("%s: instructions %q, want %q", testCase.siteType, steps, testCase.steps)
		}
		if strings.Contains(plan.Generated, "<no value>") {
			t.Errorf("%s: template left a gap:\n%s", testCase.siteType, plan.Generated)
		}
		// Every JSON-form line must be valid JSON after the instruction.
		for _, line := range strings.Split(plan.Generated, "\n") {
			var index int = strings.Index(line, "[")
			if index < 0 || strings.HasPrefix(strings.TrimSpace(line), "#") {
				continue
			}
			var parsed []string
			if json.Unmarshal([]byte(line[index:]), &parsed) != nil {
				t.Errorf("%s: not valid exec form: %s", testCase.siteType, line)
			}
		}
	}
	var plan BuildPlan
	var err error
	plan, err = Plan(Static, Config{})
	if err != nil || !strings.Contains(string(plan.Extra[".autohoster-nginx.conf"]), "listen 8080") {
		t.Errorf("static nginx config: %v", err)
	}
	plan, err = Plan(CustomDockerfile, Config{DockerfilePath: "deploy/Dockerfile", ContainerPort: 9000})
	if err != nil || plan.Dockerfile != "deploy/Dockerfile" || plan.SitePrefix != "" || plan.Generated != "" {
		t.Errorf("custom plan %+v, %v", plan, err)
	}
	_, err = Plan(NodeJS, Config{StartCommand: "a;b"})
	if err == nil {
		t.Error("invalid settings planned")
	}
}

func TestRunSpecs(t *testing.T) {
	var spec RunSpec
	var err error
	spec, err = Run(Static, Config{})
	if err != nil || spec.ContainerPort != 8080 || !spec.ReadOnlyRoot || spec.Tmpfs["/tmp"] == "" {
		t.Errorf("static: %+v %v", spec, err)
	}
	spec, err = Run(CustomDockerfile, Config{ContainerPort: 5000})
	if err != nil || spec.ContainerPort != 5000 || spec.ReadOnlyRoot {
		t.Errorf("custom: %+v %v", spec, err)
	}
	spec, err = Run(PHP, Config{})
	if err != nil || spec.ContainerPort != 8080 || !spec.ReadOnlyRoot || spec.Tmpfs["/tmp"] == "" {
		t.Errorf("php: %+v %v", spec, err)
	}
	_, err = Run(Compose, Config{})
	if err == nil {
		t.Error("compose run spec")
	}
}

func TestImagesArePinned(t *testing.T) {
	for _, ref := range BaseImages() {
		var at int = strings.Index(ref, "@sha256:")
		if at < 0 || len(ref)-at-len("@sha256:") != 64 {
			t.Errorf("not pinned by digest: %s", ref)
		}
	}
}
