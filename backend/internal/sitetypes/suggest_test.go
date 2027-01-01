package sitetypes

import "testing"

func TestSuggest(t *testing.T) {
	type suggestCase struct {
		name     string
		files    []string
		contents map[string]string
		want     Type // "" = nothing
		check    func(config Config) bool
	}
	var cases []suggestCase = []suggestCase{
		{"plain html", []string{"README.md", "index.html"}, nil, Static, func(c Config) bool { return c.WebRoot == "." && c.BuildCommand == "" }},
		{"docs folder", []string{"docs/index.html"}, nil, Static, func(c Config) bool { return c.WebRoot == "docs" }},
		{"dockerfile", []string{"Dockerfile", "package.json"}, map[string]string{"Dockerfile": "FROM x\nexpose 9000/tcp\n"}, CustomDockerfile, func(c Config) bool { return c.ContainerPort == 9000 }},
		{"dockerfile without a port", []string{"Dockerfile"}, map[string]string{"Dockerfile": "FROM x\nEXPOSE $PORT\n"}, CustomDockerfile, func(c Config) bool { return c.ContainerPort == 0 && c.DockerfilePath == "Dockerfile" }},
		{"laravel", []string{"artisan", "composer.json", "package.json", "public/index.php"}, nil, PHP, func(c Config) bool { return c.ComposerInstall && c.WebRoot == "public" }},
		{"plain php", []string{"index.php"}, nil, PHP, func(c Config) bool { return !c.ComposerInstall && c.WebRoot == "." }},
		{"django", []string{"manage.py", "mysite/wsgi.py", "requirements.txt"}, nil, PythonGunicorn, func(c Config) bool { return c.App == "mysite.wsgi:application" }},
		{"flask", []string{"app.py", "requirements.txt"}, map[string]string{"requirements.txt": "Flask==3\n"}, PythonGunicorn, func(c Config) bool { return c.App == "app:app" }},
		{"fastapi", []string{"app/main.py", "requirements.txt"}, map[string]string{"requirements.txt": "fastapi[standard]>=1\n"}, PythonUvicorn, func(c Config) bool { return c.App == "app.main:app" }},
		{"express", []string{"package.json", "package-lock.json"}, map[string]string{"package.json": `{"scripts":{"start":"node x"},"dependencies":{"express":"5"}}`}, NodeJS,
			func(c Config) bool { return c.InstallCommand == "npm ci" && c.BuildCommand == "" }},
		{"next", []string{"package.json"}, map[string]string{"package.json": `{"scripts":{"build":"next build","start":"next start"},"dependencies":{"next":"16"}}`}, NodeJS,
			func(c Config) bool { return c.InstallCommand == "npm install" && c.BuildCommand == "npm run build" }},
		{"vite", []string{"index.html", "package.json", "yarn.lock"}, map[string]string{"package.json": `{"scripts":{"build":"vite build"},"devDependencies":{"vite":"8"}}`}, Static,
			func(c Config) bool {
				return c.BuildCommand == "npm run build" && c.OutputDir == "dist" && c.InstallCommand == "yarn install --frozen-lockfile"
			}},
		{"broken package.json", []string{"index.html", "package.json"}, map[string]string{"package.json": "{"}, Static, func(c Config) bool { return c.BuildCommand == "" }},
		{"odd module name", []string{"manage.py", "my site;x/wsgi.py"}, nil, PythonGunicorn, func(c Config) bool { return c.App == "app:app" }},
		{"nothing", []string{"README.md", "main.go"}, nil, "", nil},
	}
	for _, testCase := range cases {
		var got Suggestion
		var ok bool
		got, ok = Suggest(testCase.files, testCase.contents)
		if ok != (testCase.want != "") || got.Type != testCase.want {
			t.Errorf("%s: %+v %v", testCase.name, got, ok)
			continue
		}
		if ok && (!testCase.check(got.Config) || got.Reason == "") {
			t.Errorf("%s: settings %+v (%s)", testCase.name, got.Config, got.Reason)
		}
	}
}
