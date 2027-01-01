package server

import (
	"context"
	"errors"
	"net/http"
	"path"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/sitefs"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// Limits and defaults of the site form (ROUTES.md §2).
const (
	maxSiteNameChars   int    = 64
	maxRepoURLBytes    int    = 512
	maxHealthPathBytes int    = 255
	maxMountPathBytes  int    = 255
	defaultHealthPath  string = "/"
	defaultMountPath   string = "/data"
	minSitePort        int    = 1024
	maxSitePort        int    = 65535
)

var (
	siteNamePattern   *regexp.Regexp = regexp.MustCompile(`^[\p{L}\p{N}_-]+( [\p{L}\p{N}_-]+)*$`)
	healthPathPattern *regexp.Regexp = regexp.MustCompile(`^/[A-Za-z0-9._~/?=&%+-]*$`)
	mountPathPattern  *regexp.Regexp = regexp.MustCompile(`^/[A-Za-z0-9._/-]+$`)
)

// reservedMounts are container paths the data folder may not be mounted on
// or under: the system, the app itself (/app, /site) and the tmpfs (/tmp).
var reservedMounts []string = []string{
	"/app", "/bin", "/boot", "/dev", "/etc", "/lib", "/lib64", "/proc", "/root", "/run",
	"/sbin", "/site", "/sys", "/tmp", "/usr", "/var",
}

// typeFields are the form fields of the type settings, by sitetypes.Config
// JSON name (ROUTES.md §2 uses the same names).
var typeFields []string = []string{
	"pythonVersion", "nodeVersion", "requirementsFile", "app", "workers", "webRoot",
	"installCommand", "buildCommand", "outputDir", "startCommand", "dockerfilePath", "containerPort",
	"phpVersion", "composerInstall",
}

// siteSpec is a checked site form: what gets stored.
type siteSpec struct {
	RepoURL    string // "" = no repository
	Branch     string // "" = the repository's default branch (resolved by the check)
	Name       string
	FolderName string
	Port       uint16 // 0 = next free port
	Type       sitetypes.Type
	Config     sitetypes.Config
	HealthPath string
	MountPath  string
	AutoDeploy bool
	// PollSeconds is how often to look for new commits; nil = webhook only.
	PollSeconds *uint32
	// DraftKeyID is the deploy key made on the "Host a site" form ("" = none).
	DraftKeyID string
}

// defaultPollSeconds is the poll interval of new sites.
const defaultPollSeconds string = "300"

// draftKeyPattern is the form of a deploy key draft's id.
var draftKeyPattern *regexp.Regexp = regexp.MustCompile(`^[0-9a-f]{32}$`)

// pollText is a stored poll interval as the form's choice.
func pollText(seconds *uint32) string {
	if seconds == nil {
		return "0"
	}
	return strconv.FormatUint(uint64(*seconds), 10)
}

// checkPoll reads the poll interval. An interval set by hand in MySQL is
// kept when the form sends it back.
func checkPoll(value string) (*uint32, string) {
	if value == "0" {
		return nil, ""
	}
	var seconds uint64
	var err error
	seconds, err = strconv.ParseUint(value, 10, 32)
	if err != nil || seconds < 60 || seconds > 86400 {
		return nil, "choose one of the intervals"
	}
	var out uint32 = uint32(seconds)
	return &out, ""
}

// readSiteForm copies the posted form into the view's values.
func readSiteForm(r *http.Request) components.SiteFormValues {
	var values components.SiteFormValues = components.SiteFormValues{
		RepoURL:      strings.TrimSpace(r.PostFormValue("repoUrl")),
		Branch:       strings.TrimSpace(r.PostFormValue("branch")),
		Name:         strings.TrimSpace(r.PostFormValue("name")),
		FolderName:   strings.TrimSpace(r.PostFormValue("folderName")),
		Port:         strings.TrimSpace(r.PostFormValue("port")),
		SiteType:     strings.TrimSpace(r.PostFormValue("siteType")),
		HealthPath:   strings.TrimSpace(r.PostFormValue("healthCheckPath")),
		MountPath:    strings.TrimSpace(r.PostFormValue("dataMountPath")),
		AutoDeploy:   r.PostFormValue("autoDeploy") == "true",
		PollInterval: strings.TrimSpace(r.PostFormValue("pollInterval")),
		DraftKeyID:   strings.TrimSpace(r.PostFormValue("draftKeyId")),
		Type:         map[string]string{},
	}
	if values.PollInterval == "" {
		values.PollInterval = defaultPollSeconds
	}
	for _, field := range typeFields {
		values.Type[field] = strings.TrimSpace(r.PostFormValue(field))
	}
	return values
}

// typeConfigOf reads the type settings out of the form values. A number
// that doesn't parse becomes -1, which Normalize refuses.
func typeConfigOf(values components.SiteFormValues) sitetypes.Config {
	var number = func(text string) int {
		if text == "" {
			return 0
		}
		var value int
		var err error
		value, err = strconv.Atoi(text)
		if err != nil || value < 0 {
			return -1
		}
		return value
	}
	return sitetypes.Config{
		PythonVersion:    values.Type["pythonVersion"],
		NodeVersion:      values.Type["nodeVersion"],
		RequirementsFile: values.Type["requirementsFile"],
		App:              values.Type["app"],
		Workers:          number(values.Type["workers"]),
		WebRoot:          values.Type["webRoot"],
		InstallCommand:   values.Type["installCommand"],
		BuildCommand:     values.Type["buildCommand"],
		OutputDir:        values.Type["outputDir"],
		StartCommand:     values.Type["startCommand"],
		DockerfilePath:   values.Type["dockerfilePath"],
		ContainerPort:    number(values.Type["containerPort"]),
		PHPVersion:       values.Type["phpVersion"],
		ComposerInstall:  values.Type["composerInstall"] == "true",
	}
}

// valuesOfConfig fills the type fields of a form from stored settings.
func valuesOfConfig(config sitetypes.Config) map[string]string {
	var text = func(value int) string {
		if value == 0 {
			return ""
		}
		return strconv.Itoa(value)
	}
	var composer string
	if config.ComposerInstall {
		composer = "true"
	}
	return map[string]string{
		"phpVersion": config.PHPVersion, "composerInstall": composer,
		"pythonVersion": config.PythonVersion, "nodeVersion": config.NodeVersion,
		"requirementsFile": config.RequirementsFile, "app": config.App, "workers": text(config.Workers),
		"webRoot": config.WebRoot, "installCommand": config.InstallCommand, "buildCommand": config.BuildCommand,
		"outputDir": config.OutputDir, "startCommand": config.StartCommand,
		"dockerfilePath": config.DockerfilePath, "containerPort": text(config.ContainerPort),
	}
}

// checkRepoURL checks a repository URL's form (not that it is reachable).
func checkRepoURL(repoURL string) string {
	if repoURL == "" {
		return ""
	}
	if len(repoURL) > maxRepoURLBytes {
		return "the repository URL is longer than 512 characters"
	}
	var err error
	_, err = gitops.ValidateRepoURL(repoURL)
	if err != nil {
		return err.Error()
	}
	return ""
}

// checkSiteName checks a site's display name.
func checkSiteName(name string) string {
	if name == "" {
		return "enter a name"
	}
	if utf8.RuneCountInString(name) > maxSiteNameChars || !siteNamePattern.MatchString(name) {
		return "names are 1–64 characters: letters, digits, single spaces, - and _"
	}
	return ""
}

// checkPortText checks the optional port field (the range and the
// deny-list are checked by the ports service).
func checkPortText(text string) (uint16, string) {
	if text == "" {
		return 0, ""
	}
	var port int
	var err error
	port, err = strconv.Atoi(text)
	if err != nil || port < minSitePort || port > maxSitePort {
		return 0, "the port must be a number from 1024 to 65535, or empty for the next free port"
	}
	return uint16(port), "" // #nosec G115 -- checked to be 1024–65535 above
}

// checkHealthPath checks the health check path.
func checkHealthPath(value string) string {
	if len(value) > maxHealthPathBytes || !healthPathPattern.MatchString(value) {
		return "the health check path starts with / and has only letters, digits and . _ ~ / ? = & % + -"
	}
	return ""
}

// checkMountPath checks where the data folder is mounted in the container.
func checkMountPath(value string) string {
	if len(value) > maxMountPathBytes || !mountPathPattern.MatchString(value) || path.Clean(value) != value || value == "/" {
		return "the data path is an absolute path like /data, with letters, digits, . _ - and /"
	}
	for _, reserved := range reservedMounts {
		if value == reserved || strings.HasPrefix(value, reserved+"/") {
			return value + " is used by the system or the app; choose another path, like /data"
		}
	}
	return ""
}

// checkSiteForm checks everything about the form that needs neither the
// database nor the network. folderFixed is set when editing (the folder
// can't change). The errors are keyed by form field.
func checkSiteForm(ctx context.Context, values components.SiteFormValues, folderFixed bool) (siteSpec, map[string]string) {
	var errs map[string]string = map[string]string{}
	var spec siteSpec = siteSpec{
		RepoURL:    values.RepoURL,
		Branch:     values.Branch,
		Name:       values.Name,
		FolderName: values.FolderName,
		Type:       sitetypes.Type(values.SiteType),
		HealthPath: values.HealthPath,
		MountPath:  values.MountPath,
		AutoDeploy: values.AutoDeploy && values.RepoURL != "",
	}
	var message string = checkRepoURL(spec.RepoURL)
	if message != "" {
		errs["repoUrl"] = message
	}
	if spec.RepoURL != "" {
		spec.PollSeconds, message = checkPoll(values.PollInterval)
		if message != "" {
			errs["pollInterval"] = message
		}
		if values.DraftKeyID != "" && !draftKeyPattern.MatchString(values.DraftKeyID) {
			errs["repoUrl"] = errDraftKeyGone.Error()
		}
		spec.DraftKeyID = values.DraftKeyID
	}
	if spec.RepoURL == "" {
		spec.Branch = ""
	} else if spec.Branch != "" {
		var err error = gitops.ValidateBranch(ctx, spec.Branch)
		if err != nil {
			errs["branch"] = err.Error()
		}
	}
	message = checkSiteName(spec.Name)
	if message != "" {
		errs["name"] = message
	}
	if !folderFixed {
		var err error = sitefs.ValidateFolderName(spec.FolderName)
		if err != nil {
			errs["folderName"] = err.Error()
		}
	}
	spec.Port, message = checkPortText(values.Port)
	if message != "" {
		errs["port"] = message
	}
	if spec.HealthPath == "" {
		spec.HealthPath = defaultHealthPath
	}
	message = checkHealthPath(spec.HealthPath)
	if message != "" {
		errs["healthCheckPath"] = message
	}
	if spec.MountPath == "" {
		spec.MountPath = defaultMountPath
	}
	message = checkMountPath(spec.MountPath)
	if message != "" {
		errs["dataMountPath"] = message
	}
	var typeErrs sitetypes.FieldErrors
	spec.Config, typeErrs = sitetypes.Normalize(spec.Type, typeConfigOf(values))
	for field, text := range typeErrs {
		errs[field] = text
	}
	return spec, errs
}

// typeSettingsProblem joins the type settings' errors into one text for
// the live check, or "" when they are fine.
func typeSettingsProblem(errs map[string]string) string {
	var parts []string
	for _, field := range append([]string{"siteType"}, typeFields...) {
		var text string
		var ok bool
		text, ok = errs[field]
		if ok {
			parts = append(parts, components.FieldLabel(field)+": "+text)
		}
	}
	return strings.Join(parts, "; ")
}

// errSiteLimit and errSiteBlocked are why an account can't host a site.
var (
	errSiteLimit   error = errors.New("site limit reached")
	errSiteBlocked error = errors.New("new sites are blocked")
	// errDraftKeyGone: the form's deploy key was made more than an hour ago.
	errDraftKeyGone error = errors.New("the deploy key has expired (1 hour): create a new one, replace it in the repository and check again")
)
