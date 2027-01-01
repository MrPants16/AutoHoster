package sitetypes

import (
	"bytes"
	"embed"
	"encoding/json"
	"fmt"
	"path"
	"strconv"
	"strings"
	"text/template"
)

// templateFiles are the embedded Dockerfile templates.
//
//go:embed templates/*.tmpl
var templateFiles embed.FS

// templates is parsed once; a broken template fails at start, in tests.
var templates *template.Template = template.Must(template.ParseFS(templateFiles, "templates/*.tmpl"))

// Names inside the build context. Generated files use the reserved prefix,
// so no file of a site can collide with them (sitefs.ReservedPrefix).
const (
	GeneratedDockerfile string = ".autohoster-dockerfile"
	nginxConfigFile     string = ".autohoster-nginx.conf"
	phpIniFile          string = ".autohoster-php.ini"
	apachePortsFile     string = ".autohoster-apache-ports.conf"
	apacheConfigFile    string = ".autohoster-apache.conf"
	phpStartFile        string = ".autohoster-php-start.sh"
	// SiteDir is where the site's files go in the build context of a
	// generated Dockerfile ("" for Custom Dockerfile: the folder is the
	// context, as its Dockerfile expects).
	siteDir string = "site"
)

// BuildPlan says how to build a site.
type BuildPlan struct {
	// Dockerfile is the path of the Dockerfile inside the build context.
	Dockerfile string
	// SitePrefix is the folder the site's files are put under in the
	// context ("site" for generated Dockerfiles, "" for Custom Dockerfile).
	SitePrefix string
	// Extra are generated files added to the context (name → content).
	Extra map[string][]byte
	// Generated is the generated Dockerfile, shown by "View Dockerfile"
	// ("" for Custom Dockerfile).
	Generated string
}

// templateData is filled for the templates. Every value that comes from
// the site's settings is JSON-encoded (or a validated number) here, never
// in the template.
type templateData struct {
	NodeImage          string
	PythonImage        string
	NginxImage         string
	PHPImage           string
	ComposerImage      string // "" = no composer install
	WebRootTarget      string
	InstallCommand     string
	BuildCommand       string
	StartCommand       string
	OutputSource       string
	WebRootSource      string
	RequirementsSource string
	App                string
	Workers            string
}

// jsonString encodes a validated value for a JSON-form instruction.
func jsonString(value string) string {
	var encoded []byte
	encoded, _ = json.Marshal(value)
	return string(encoded)
}

// sitePath is a path inside the site folder, in the build context.
func sitePath(name string, folder bool) string {
	name = strings.TrimSuffix(name, "/")
	if name == "." || name == "" {
		return siteDir + "/"
	}
	if folder {
		return siteDir + "/" + name + "/"
	}
	return siteDir + "/" + name
}

// Plan returns how to build a site of type t with the (normalized)
// settings config.
func Plan(t Type, config Config) (BuildPlan, error) {
	var normalized Config
	var errs FieldErrors
	normalized, errs = Normalize(t, config)
	if errs != nil {
		return BuildPlan{}, fmt.Errorf("site settings are not valid: %v", map[string]string(errs))
	}
	config = normalized
	if t == CustomDockerfile {
		return BuildPlan{Dockerfile: config.DockerfilePath}, nil
	}
	var data templateData = templateData{NginxImage: mirrored(nginxImage)}
	var name string = string(t) + ".Dockerfile.tmpl"
	var extra map[string][]byte = map[string][]byte{}
	switch t {
	case Static:
		data.WebRootSource = jsonString(sitePath(config.WebRoot, true))
		if config.BuildCommand != "" {
			data.NodeImage = imageFor(nodeImages, config.NodeVersion)
			data.InstallCommand = execForm(config.InstallCommand)
			data.BuildCommand = execForm(config.BuildCommand)
			data.OutputSource = jsonString("/src/" + strings.TrimSuffix(config.OutputDir, "/") + "/")
		}
		var err error
		extra[nginxConfigFile], err = fixedFile("nginx.conf.tmpl")
		if err != nil {
			return BuildPlan{}, err
		}
	case PHP:
		data.PHPImage = imageFor(phpImages, config.PHPVersion)
		if config.ComposerInstall {
			data.ComposerImage = mirrored(composerImage)
		}
		data.WebRootTarget = jsonString(path.Join("/app", config.WebRoot))
		extra[apachePortsFile] = []byte("Listen 8080\n")
		for file, source := range map[string]string{
			apacheConfigFile: "php-apache.conf.tmpl", phpIniFile: "php.ini.tmpl", phpStartFile: "php-start.sh.tmpl",
		} {
			var err error
			extra[file], err = fixedFile(source)
			if err != nil {
				return BuildPlan{}, err
			}
		}
	case PythonGunicorn, PythonUvicorn:
		data.PythonImage = imageFor(pythonImages, config.PythonVersion)
		data.RequirementsSource = jsonString(sitePath(config.RequirementsFile, false))
		data.App = jsonString(config.App)
		data.Workers = jsonString(strconv.Itoa(config.Workers))
	case NodeJS:
		data.NodeImage = imageFor(nodeImages, config.NodeVersion)
		data.InstallCommand = execForm(config.InstallCommand)
		if config.BuildCommand != "" {
			data.BuildCommand = execForm(config.BuildCommand)
		}
		data.StartCommand = execForm(config.StartCommand)
	default:
		return BuildPlan{}, ErrUnknownType
	}
	var out bytes.Buffer
	var err error = templates.ExecuteTemplate(&out, name, data)
	if err != nil {
		return BuildPlan{}, err
	}
	extra[GeneratedDockerfile] = out.Bytes()
	return BuildPlan{Dockerfile: GeneratedDockerfile, SitePrefix: siteDir, Extra: extra, Generated: out.String()}, nil
}

// fixedFile renders a generated file that has no settings in it.
func fixedFile(name string) ([]byte, error) {
	var out bytes.Buffer
	var err error = templates.ExecuteTemplate(&out, name, nil)
	if err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}

// RunSpec is how a site's container runs.
type RunSpec struct {
	ContainerPort uint16
	ReadOnlyRoot  bool
	Tmpfs         map[string]string
}

// tmpTmpfs is a small writable /tmp for read-only containers.
const tmpTmpfs string = "rw,noexec,nosuid,nodev,size=64m"

// Run returns the container settings of type t.
func Run(t Type, config Config) (RunSpec, error) {
	switch t {
	case Static, PHP:
		return RunSpec{ContainerPort: 8080, ReadOnlyRoot: true, Tmpfs: map[string]string{"/tmp": tmpTmpfs}}, nil
	case PythonGunicorn, PythonUvicorn:
		return RunSpec{ContainerPort: 8000, ReadOnlyRoot: true, Tmpfs: map[string]string{"/tmp": tmpTmpfs}}, nil
	case NodeJS:
		return RunSpec{ContainerPort: 3000, ReadOnlyRoot: true, Tmpfs: map[string]string{"/tmp": tmpTmpfs}}, nil
	case CustomDockerfile:
		if config.ContainerPort < MinPort || config.ContainerPort > MaxPort {
			return RunSpec{}, fmt.Errorf("container port %d is not valid", config.ContainerPort)
		}
		// The image is the owner's own; it may write anywhere in it.
		return RunSpec{ContainerPort: uint16(config.ContainerPort)}, nil // #nosec G115 -- checked against 1–65535 above
	}
	return RunSpec{}, ErrUnknownType
}
