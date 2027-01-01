package sitetypes

// BaseImage is a base image, pinned by digest: it changes only when this
// list is updated on purpose (PLANNING.md §6.1), never silently.
type BaseImage struct {
	Version string // shown in the dropdown
	Ref     string // name:tag@sha256:…
}

// Supported language versions. Update the digests with
// `docker pull <tag>` and `docker image inspect --format '{{index .RepoDigests 0}}' <tag>`.
var pythonImages []BaseImage = []BaseImage{
	{Version: "3.15", Ref: "python:3.15-slim@sha256:0f67aa500f18586fe4e9bb124c4431661e28e5254fddab76027fc8b8fc751b8a"},
	{Version: "3.14", Ref: "python:3.14-slim@sha256:6d1ef73b35eb9aa9e2e268517bc82e2e8ec7a74dbac397b46c70b020331084d0"},
	{Version: "3.13", Ref: "python:3.13-slim@sha256:8ecf205d1da0963036b80808e1d91b2a92c6eb305ecf9e663b5b4934e33d0f1f"},
	{Version: "3.12", Ref: "python:3.12-slim@sha256:df5f432ededef71dda688441d1e57f631b2427541ac6cce5cf65da41745d3f76"},
}

var nodeImages []BaseImage = []BaseImage{
	{Version: "26", Ref: "node:26-slim@sha256:a74d637856659a6f5bb7e8e815a0c9c0be1901711ae0d0279c1e8a53e8d0c27e"},
	{Version: "24", Ref: "node:24-slim@sha256:57701ab7c5e907b8a28c043c4ae5dad66156fc2016bc05602f07d688cf2c0202"},
	{Version: "22", Ref: "node:22-slim@sha256:c88745c2d38bc82ba20d2bdfdb18423b1d2b8968dbcfc6dbae140044ed14b31e"},
}

var phpImages []BaseImage = []BaseImage{
	{Version: "8.6", Ref: "php:8.6-apache@sha256:e3165d36189834070b41574d388dbd831cc5ecfefe0e925e2bcc49dfdf42fca5"},
	{Version: "8.5", Ref: "php:8.5-apache@sha256:482f5e761acf3dae9115046094165205ec33f6492de9d0f1fc714a634f2b2d5e"},
	{Version: "8.4", Ref: "php:8.4-apache@sha256:1811802e779f3f1926156ff8d1b299437cc161cd8272c2db0144bb79273fcff9"},
	{Version: "8.3", Ref: "php:8.3-apache@sha256:358bdcd2649e07dd0a5f77e0e2790d55665685c313c138e9d3e9cd8183e3ebdc"},
}

// composerImage runs composer install in a build stage of its own.
const composerImage string = "composer:2@sha256:e9b7acaf51666397cca0df2e570b7e1bf01a3bb8154737244025b6e215baaa0e"

// nginxImage serves static sites (nginx 1.30, runs as uid 101, port 8080).
const nginxImage string = "nginxinc/nginx-unprivileged:stable-alpine@sha256:f5116ed4606f3eb015dd4a8e28cb9b351476dc0ad4bc6e9f93b19cec130cdf03"

// Defaults for new sites.
const (
	DefaultPythonVersion string = "3.14"
	DefaultNodeVersion   string = "24"
	DefaultPHPVersion    string = "8.5"
)

// PythonVersions returns the versions for the dropdown, newest first.
func PythonVersions() []string {
	return versions(pythonImages)
}

// NodeVersions returns the versions for the dropdown, newest first.
func NodeVersions() []string {
	return versions(nodeImages)
}

// PHPVersions returns the versions for the dropdown, newest first.
func PHPVersions() []string {
	return versions(phpImages)
}

func versions(images []BaseImage) []string {
	var out []string = make([]string, 0, len(images))
	for _, image := range images {
		out = append(out, image.Version)
	}
	return out
}

// mirror maps a pinned image to the name builds use (nil: unchanged).
var mirror func(ref string) string

// SetImageMirror makes builds use other names for the pinned base images,
// for a local registry mirror (or the integration tests). Call it before
// any build; nil restores the pinned names.
func SetImageMirror(mapping func(ref string) string) {
	mirror = mapping
}

// mirrored applies the mirror to a pinned image.
func mirrored(ref string) string {
	if mirror == nil || ref == "" {
		return ref
	}
	return mirror(ref)
}

// imageFor returns the pinned image of a version ("" if unknown).
func imageFor(images []BaseImage, version string) string {
	for _, image := range images {
		if image.Version == version {
			return mirrored(image.Ref)
		}
	}
	return ""
}

// BaseImages returns every pinned image (for pre-pulling and the docs).
func BaseImages() []string {
	var out []string
	for _, image := range pythonImages {
		out = append(out, image.Ref)
	}
	for _, image := range nodeImages {
		out = append(out, image.Ref)
	}
	for _, image := range phpImages {
		out = append(out, image.Ref)
	}
	return append(out, composerImage, nginxImage)
}
