package server

import (
	"context"
	"net/http"

	"github.com/mrpants16/autohoster/backend/internal/accounts"
	"github.com/mrpants16/autohoster/backend/internal/gitops"
	"github.com/mrpants16/autohoster/backend/internal/sitetypes"
	"github.com/mrpants16/autohoster/backend/internal/web/components"
)

// handleSuggestType looks at the repository's files and pre-fills the site
// type and its settings (POST /sites/new/suggest-type). The body is the
// whole form; when nothing can be suggested, its choice stays.
func (s *Server) handleSuggestType(w http.ResponseWriter, r *http.Request) {
	var identity accounts.Identity = identityOf(r)
	if !s.allow(w, r, s.siteLimits.repo, userKey(identity)) {
		return
	}
	var values components.SiteFormValues = readSiteForm(r)
	var definition sitetypes.Definition
	var known bool
	definition, known = sitetypes.Lookup(sitetypes.Type(values.SiteType))
	if !known || !definition.Available {
		values.SiteType = string(sitetypes.Static)
	}
	var note components.CheckView
	var suggestion sitetypes.Suggestion
	suggestion, note = s.suggestType(r.Context(), identity, values)
	if note.OK {
		values.SiteType = string(suggestion.Type)
		values.Type = valuesOfConfig(suggestion.Config)
	}
	s.render(w, r, http.StatusOK, components.TypeChoice(typeOptions(), typeFieldsView(values.SiteType, values.Type, nil), note))
}

// suggestType reads the repository and returns what it points to, with the
// text for the form.
func (s *Server) suggestType(ctx context.Context, identity accounts.Identity, values components.SiteFormValues) (sitetypes.Suggestion, components.CheckView) {
	var spec siteSpec = siteSpec{RepoURL: values.RepoURL, Branch: values.Branch}
	var problem string = checkRepoURL(spec.RepoURL)
	if spec.RepoURL == "" {
		problem = "enter the repository URL first"
	}
	if problem == "" && spec.Branch != "" && gitops.ValidateBranch(ctx, spec.Branch) != nil {
		problem = gitops.ErrInvalidBranch.Error()
	}
	if problem != "" {
		return sitetypes.Suggestion{}, components.CheckView{Text: problem}
	}
	if draftKeyPattern.MatchString(values.DraftKeyID) {
		spec.DraftKeyID = values.DraftKeyID
	}
	var branch string
	var err error
	branch, err = s.resolveBranch(ctx, identity, spec)
	if err != nil {
		return sitetypes.Suggestion{}, components.CheckView{Text: repoProblem(err)}
	}
	var runner gitops.Runner
	runner, err = s.formGit(ctx, identity, spec)
	if err != nil {
		return sitetypes.Suggestion{}, components.CheckView{Text: repoProblem(err)}
	}
	var files []string
	var contents map[string]string
	files, contents, err = runner.Peek(ctx, spec.RepoURL, branch, sitetypes.SuggestFiles)
	if err != nil {
		s.logger.Info("reading a repository for a type suggestion failed", "err", err)
		return sitetypes.Suggestion{}, components.CheckView{Text: "the repository couldn't be read quickly enough; choose the type yourself"}
	}
	var suggestion sitetypes.Suggestion
	var found bool
	suggestion, found = sitetypes.Suggest(files, contents)
	if !found {
		return sitetypes.Suggestion{}, components.CheckView{Text: "the repository's files don't point to a type; choose it yourself"}
	}
	var definition sitetypes.Definition
	definition, _ = sitetypes.Lookup(suggestion.Type)
	return suggestion, components.CheckView{OK: true, Text: definition.Label + ": " + suggestion.Reason + ". Check the settings below."}
}
