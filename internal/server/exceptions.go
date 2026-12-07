package server

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"connectrpc.com/connect"
	"google.golang.org/protobuf/types/known/timestamppb"
	"gopkg.in/yaml.v3"

	forgev1 "github.com/showmino/forge/gen/forge/v1"
	"github.com/showmino/forge/internal/github"
	"github.com/showmino/forge/internal/infrastructure"
	"github.com/showmino/forge/internal/manifest"
	"github.com/showmino/forge/internal/repositories"
	"github.com/showmino/forge/internal/store"
)

// ExceptionGitHub is what exceptions need of GitHub (*github.Client).
type ExceptionGitHub interface {
	ProposeFiles(ctx context.Context, owner, repo string, p github.Proposal) (string, error)
	PullsForCommit(ctx context.Context, owner, repo, sha string) ([]github.Pull, error)
	PullReviews(ctx context.Context, owner, repo string, number int) ([]github.Review, error)
	TeamMember(ctx context.Context, org, slug, login string) (bool, error)
}

var _ ExceptionGitHub = (*github.Client)(nil)

// ExceptionOptions configure the exception: a team of one may approve its
// own production runs once the platform team has merged its file.
type ExceptionOptions struct {
	// Repo reads the deploy repo's Branch, Owner/Name.
	Repo        DeployRepo
	Owner, Name string
	Branch      string
	GitHub      ExceptionGitHub
	// AdminTeams are the slugs of the teams (of ApprovalOptions.Org) whose
	// members grant exceptions: the admin groups "<org>:<slug>".
	AdminTeams      []string
	RepositoryRules *repositories.Config
}

// exceptionDir is the deploy repo's folder of exceptions. forge-api never
// commits there: an exception holds only through a reviewed pull request.
const exceptionDir = "exceptions"

func exceptionPath(svc string) string { return exceptionDir + "/" + svc + ".yaml" }

// exceptionFile is exceptions/<service>.yaml.
type exceptionFile struct {
	Service     string    `yaml:"service"`
	Team        string    `yaml:"team"`
	Reason      string    `yaml:"reason"`
	RequestedBy string    `yaml:"requestedBy"`
	RequestedAt time.Time `yaml:"requestedAt"`
}

func (a *Approvals) exceptionsReady() error {
	if err := a.ready(); err != nil {
		return err
	}
	e := a.o.Exceptions
	switch {
	case e == nil || e.Repo == nil || e.GitHub == nil:
		return connect.NewError(connect.CodeFailedPrecondition, errors.New("exceptions need the deploy repo and the GitHub App on this Forge API"))
	case len(e.AdminTeams) == 0:
		return connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("exceptions need admin groups that are teams of %s (--admin-groups %s:<team>): their members grant them", a.o.Org, a.o.Org))
	}
	return nil
}

// exception reads the exception of svc and whether it holds: the file's
// last change on the branch is the merge (squash or rebase) of a pull
// request into it whose last commit a member of an admin team other than the
// requester approved, and it names the service's team, asked after the
// service was made. nil, nil without a file.
//
// The last change must be the pull request's own merge commit: a later
// merge commit that only brings back an approved version (after a revoke)
// does not show in the file's history, so it would otherwise count. Merge
// exception pull requests with squash or rebase.
func (a *Approvals) exception(ctx context.Context, svc string) (*forgev1.Exception, error) {
	e := a.o.Exceptions
	data, err := e.Repo.Read(ctx, exceptionPath(svc), "")
	if errors.Is(err, github.ErrNotFound) {
		return nil, nil
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("read %s in the deploy repo: %w", exceptionPath(svc), err))
	}
	out := &forgev1.Exception{Service: servicePrefix + svc}
	var f exceptionFile
	if err := yaml.Unmarshal(data, &f); err != nil || f.Service != svc {
		out.Problem = fmt.Sprintf("%s is not an exception of %s", exceptionPath(svc), svc)
		return out, nil
	}
	out.Team, out.Reason, out.RequestedBy = f.Team, f.Reason, f.RequestedBy
	if !f.RequestedAt.IsZero() {
		out.RequestTime = timestamppb.New(f.RequestedAt)
	}
	// It is the team's, for this service: not one an earlier service of the
	// same name, or another team, was given.
	cur, err := a.o.Catalog.get(ctx, servicePrefix+svc)
	switch {
	case connect.CodeOf(err) == connect.CodeNotFound:
		out.Problem = servicePrefix + svc + " is not in the catalog"
		return out, nil
	case err != nil:
		return nil, err
	case f.Team != cur.GetOwnerTeam():
		out.Problem = fmt.Sprintf("it is for team %s, but %s is team %s's", f.Team, cur.GetName(), cur.GetOwnerTeam())
		return out, nil
	case cur.GetCreateTime() != nil && f.RequestedAt.Before(cur.GetCreateTime().AsTime()):
		out.Problem = "it was asked for before " + cur.GetName() + " was made: an earlier service of that name had it"
		return out, nil
	}
	hist, err := e.Repo.History(ctx, exceptionPath(svc), 1)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("read the history of %s: %w", exceptionPath(svc), err))
	}
	if len(hist) == 0 {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("%s has no history in the deploy repo", exceptionPath(svc)))
	}
	pulls, err := e.GitHub.PullsForCommit(ctx, e.Owner, e.Name, hist[0].SHA)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("read the pull request of %s: %w", shortSHA(hist[0].SHA), err))
	}
	out.Problem = fmt.Sprintf("its last change (%s) was not merged through a pull request", shortSHA(hist[0].SHA))
	for _, p := range pulls {
		if p.Merged.IsZero() || p.Base != e.Branch {
			continue
		}
		out.PullRequestUrl = p.HTMLURL
		if p.MergeCommit != hist[0].SHA {
			out.Problem = fmt.Sprintf("its last change (%s) is not the merge of %s: merge exception pull requests with squash or rebase", shortSHA(hist[0].SHA), p.HTMLURL)
			continue
		}
		by, err := adminApproval(ctx, e.GitHub, e.Owner, e.Name, a.o.Org, e.AdminTeams, p, f.RequestedBy)
		if err != nil {
			return nil, err
		}
		if by == "" {
			out.Problem = fmt.Sprintf("%s was merged without an approval of its last commit by a member of %s other than %s", p.HTMLURL, strings.Join(e.AdminTeams, " or "), f.RequestedBy)
			continue
		}
		out.Granted, out.GrantedBy, out.GrantTime, out.Problem = true, by, timestamppb.New(p.Merged), ""
		return out, nil
	}
	return out, nil
}

// adminApproval returns who of the admin teams, other than requester,
// approved p's last commit, or "" when none did.
func adminApproval(ctx context.Context, gh ExceptionGitHub, owner, repo, org string, teams []string, p github.Pull, requester string) (string, error) {
	reviews, err := gh.PullReviews(ctx, owner, repo, p.Number)
	if err != nil {
		return "", connect.NewError(connect.CodeUnavailable, fmt.Errorf("read the reviews of %s: %w", p.HTMLURL, err))
	}
	seen := make(map[string]bool)
	for _, r := range slices.Backward(reviews) {
		if r.CommitID != p.HeadSHA || r.User == "" || seen[strings.ToLower(r.User)] {
			continue
		}
		seen[strings.ToLower(r.User)] = true
		if r.State != "APPROVED" || strings.EqualFold(r.User, requester) {
			continue
		}
		for _, team := range teams {
			ok, err := gh.TeamMember(ctx, org, team, r.User)
			if err != nil {
				return "", connect.NewError(connect.CodeUnavailable, fmt.Errorf("check whether %s is in %s: %w", r.User, team, err))
			}
			if ok {
				return r.User, nil
			}
		}
	}
	return "", nil
}

// selfApproval is ApprovalOptions.SelfApproval when exceptions are set up.
func (a *Approvals) selfApproval(ctx context.Context, svc string) (bool, error) {
	ex, err := a.exception(ctx, svc)
	if err != nil {
		return false, err
	}
	return ex != nil && ex.GetGranted(), nil
}

// ExceptionGranted reports whether the service has an active, reviewed
// team-of-one exception.
func (a *Approvals) ExceptionGranted(ctx context.Context, svc string) (bool, error) {
	if a == nil || a.o.Exceptions == nil {
		return false, nil
	}
	return a.selfApproval(ctx, svc)
}

func (a *Approvals) repositoryReviewRules(ctx context.Context, svc *forgev1.Service, requireReview bool) ([]github.File, error) {
	e := a.o.Exceptions
	if e.RepositoryRules == nil {
		return nil, nil
	}
	id := strings.TrimPrefix(svc.GetName(), servicePrefix)
	path := repositories.Path(id)
	if _, err := e.Repo.Read(ctx, path, ""); errors.Is(err, github.ErrNotFound) {
		return nil, nil
	} else if err != nil {
		return nil, fmt.Errorf("read %s: %w", path, err)
	}
	data, err := e.RepositoryRules.Rules(id, svc.GetInfrastructure() != nil, requireReview)
	if err != nil {
		return nil, err
	}
	return []github.File{{Path: path, Content: data}}, nil
}

// runsNeedApproval says whether svc's production runs wait for an approval
// in Forge, which its exception then lets its team give itself: an
// infrastructure repo with production. Any other service's exception only
// waives its repository's approving review.
func runsNeedApproval(svc *forgev1.Service) bool {
	i := svc.GetInfrastructure()
	return i != nil && slices.Contains(i.GetEnvironments(), infrastructure.Production)
}

// exceptionService checks the caller may ask for (asking) or revoke the
// exception of name and returns its service. One is asked for an
// infrastructure repo with production, or for any service whose repository
// Forge protects (its rules are in the deploy repo), whose required review
// the exception waives. Any service's may be revoked, so that one never
// outlives the protection it was for.
func (a *Approvals) exceptionService(ctx context.Context, name string, asking bool) (*forgev1.Service, error) {
	if err := a.exceptionsReady(); err != nil {
		return nil, err
	}
	sid, ok := strings.CutPrefix(name, servicePrefix)
	if !ok || !manifest.ValidID(sid) {
		return nil, invalid(fmt.Sprintf("service %q must be services/<name>", name))
	}
	noteAuditService(ctx, name)
	if err := authorize(ctx, ActApprovalException, name); err != nil {
		return nil, err
	}
	svc, err := a.o.Catalog.get(ctx, name)
	if err != nil {
		return nil, err
	}
	if !asking || runsNeedApproval(svc) {
		return svc, nil
	}
	if a.o.Exceptions.RepositoryRules == nil {
		err = github.ErrNotFound
	} else {
		_, err = a.o.Exceptions.Repo.Read(ctx, repositories.Path(sid), "")
	}
	if errors.Is(err, github.ErrNotFound) {
		return nil, connect.NewError(connect.CodeFailedPrecondition, fmt.Errorf("%s has no production runs to approve and Forge does not protect its repository: an exception would change nothing", name))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("read %s in the deploy repo: %w", repositories.Path(sid), err))
	}
	return svc, nil
}

func (a *Approvals) RequestException(ctx context.Context, req *connect.Request[forgev1.RequestExceptionRequest]) (*connect.Response[forgev1.RequestExceptionResponse], error) {
	svc, err := a.exceptionService(ctx, req.Msg.GetService(), true)
	if err != nil {
		return nil, err
	}
	reason := strings.TrimSpace(req.Msg.GetReason())
	if reason == "" {
		return nil, invalid("reason is required: say why the team has nobody else to approve")
	}
	sid := strings.TrimPrefix(svc.GetName(), servicePrefix)
	p, _ := PrincipalFrom(ctx)
	f := exceptionFile{Service: sid, Team: svc.GetOwnerTeam(), Reason: reason, RequestedBy: p.Login, RequestedAt: a.o.Now().UTC().Truncate(time.Second)}
	if f.RequestedBy == "" {
		f.RequestedBy = p.Subject
	}
	data, err := yaml.Marshal(f)
	if err != nil {
		return nil, connect.NewError(connect.CodeInternal, err)
	}
	e := a.o.Exceptions
	reviewRules, err := a.repositoryReviewRules(ctx, svc, false)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("prepare the repository review waiver: %w", err))
	}
	// It waives the repository's review only when Forge protects the repo:
	// the pull request then also changes its rules.
	waives := len(reviewRules) > 0
	title := fmt.Sprintf("Exception: team %s approves its own production runs of %s", svc.GetOwnerTeam(), sid)
	ask := fmt.Sprintf("%s asks that team **%s** may approve its own production runs of **%s**, which Forge otherwise refuses "+
		"(the person who started a run may not approve it).", f.RequestedBy, svc.GetOwnerTeam(), sid)
	if waives {
		ask = strings.TrimSuffix(ask, ".") + ", and merge its own pull requests there."
	}
	if !runsNeedApproval(svc) {
		title = fmt.Sprintf("Exception: team %s merges its own pull requests in %s", svc.GetOwnerTeam(), sid)
		ask = fmt.Sprintf("%s asks that team **%s** may merge its own pull requests in **%s**, whose rules otherwise require "+
			"an approving review by someone else of the team (GitHub never lets a pull request's author approve it).", f.RequestedBy, svc.GetOwnerTeam(), sid)
	}
	url, err := e.GitHub.ProposeFiles(ctx, e.Owner, e.Name, github.Proposal{
		Branch:  fmt.Sprintf("forge/exception-%s-%d", sid, f.RequestedAt.Unix()),
		Fresh:   true,
		Title:   title,
		Message: fmt.Sprintf("exception for %s, asked by %s\n\n%s", sid, f.RequestedBy, reason),
		Body: fmt.Sprintf("%s\n\n> %s\n\nMerge this only if the team has nobody else who could approve. "+
			"It holds once **squash-merged** with an approval of its last commit by a member of %s other than %s (Forge checks on GitHub)%s. "+
			"Revoke it with `forge approval exception revoke %s`.",
			ask, reason, strings.Join(e.AdminTeams, " or "), f.RequestedBy, waiving(waives), sid),
		Files:  []github.File{{Path: exceptionPath(sid), Content: data}},
		Update: reviewRules,
	})
	if errors.Is(err, github.ErrFileExists) {
		return nil, connect.NewError(connect.CodeAlreadyExists, fmt.Errorf("%s has an exception already (%s); see forge approval exception list", svc.GetName(), exceptionPath(sid)))
	}
	if errors.Is(err, github.ErrBranchExists) {
		return nil, connect.NewError(connect.CodeAborted, errors.New("a request for it was opened at the same moment; try again"))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("open the pull request in %s/%s: %w", e.Owner, e.Name, err))
	}
	noteAuditDetail(ctx, "pull_request", url)
	return connect.NewResponse(&forgev1.RequestExceptionResponse{PullRequestUrl: url}), nil
}

func (a *Approvals) RevokeException(ctx context.Context, req *connect.Request[forgev1.RevokeExceptionRequest]) (*connect.Response[forgev1.RevokeExceptionResponse], error) {
	svc, err := a.exceptionService(ctx, req.Msg.GetService(), false)
	if err != nil {
		return nil, err
	}
	sid := strings.TrimPrefix(svc.GetName(), servicePrefix)
	p, _ := PrincipalFrom(ctx)
	by := p.Login
	if by == "" {
		by = p.Subject
	}
	reason := strings.TrimSpace(req.Msg.GetReason())
	e := a.o.Exceptions
	reviewRules, err := a.repositoryReviewRules(ctx, svc, true)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("prepare repository review requirements: %w", err))
	}
	ends := "its team may no longer approve its own production runs"
	if len(reviewRules) > 0 {
		ends += ", and its pull requests need an approving review again"
	}
	if !runsNeedApproval(svc) {
		ends = "its pull requests need an approving review by someone else of its team again"
	}
	url, err := e.GitHub.ProposeFiles(ctx, e.Owner, e.Name, github.Proposal{
		Branch:  fmt.Sprintf("forge/revoke-exception-%s-%d", sid, a.o.Now().Unix()),
		Fresh:   true,
		Title:   fmt.Sprintf("Revoke the exception of %s", sid),
		Message: fmt.Sprintf("revoke the exception of %s, asked by %s\n\n%s", sid, by, reason),
		Body:    fmt.Sprintf("%s asks to remove the exception of **%s**: once merged, %s.\n\n> %s", by, sid, ends, reason),
		Remove:  []string{exceptionPath(sid)},
		Update:  reviewRules,
	})
	if errors.Is(err, github.ErrNotFound) {
		return nil, connect.NewError(connect.CodeNotFound, fmt.Errorf("%s has no exception", svc.GetName()))
	}
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("open the pull request in %s/%s: %w", e.Owner, e.Name, err))
	}
	noteAuditDetail(ctx, "pull_request", url)
	return connect.NewResponse(&forgev1.RevokeExceptionResponse{PullRequestUrl: url}), nil
}

func (a *Approvals) ListExceptions(ctx context.Context, req *connect.Request[forgev1.ListExceptionsRequest]) (*connect.Response[forgev1.ListExceptionsResponse], error) {
	if err := a.exceptionsReady(); err != nil {
		return nil, err
	}
	if err := require(ctx, PermServicesRead); err != nil {
		return nil, err
	}
	var ids []string
	if s := req.Msg.GetService(); s != "" {
		id, ok := strings.CutPrefix(s, servicePrefix)
		if !ok || !manifest.ValidID(id) {
			return nil, invalid(fmt.Sprintf("service %q must be services/<name>", s))
		}
		ids = []string{id}
	} else {
		var err error
		if ids, err = a.exceptionIDs(ctx); err != nil {
			return nil, err
		}
	}
	out := &forgev1.ListExceptionsResponse{}
	for _, id := range ids {
		ex, err := a.exception(ctx, id)
		if err != nil && req.Msg.GetService() == "" {
			// One that cannot be checked now does not hide the others.
			ex, err = &forgev1.Exception{Service: servicePrefix + id, Problem: "could not be checked: " + err.Error()}, nil
		}
		if err != nil {
			return nil, err
		}
		if ex != nil {
			out.Exceptions = append(out.Exceptions, ex)
		}
	}
	return connect.NewResponse(out), nil
}

// dirLister lists a folder of the deploy repo in one call
// (*github.RepoFiles).
type dirLister interface {
	List(ctx context.Context, dir string) ([]string, error)
}

// exceptionIDs are the services that may have an exception: those with a
// file in exceptions/ when the deploy repo can list it, else every service
// in the catalog (one read each).
func (a *Approvals) exceptionIDs(ctx context.Context) ([]string, error) {
	l, ok := a.o.Exceptions.Repo.(dirLister)
	if !ok {
		return a.o.Catalog.ids(ctx)
	}
	names, err := l.List(ctx, exceptionDir)
	if err != nil {
		return nil, connect.NewError(connect.CodeUnavailable, fmt.Errorf("list %s in the deploy repo: %w", exceptionDir, err))
	}
	var ids []string
	for _, n := range names {
		if id, ok := strings.CutSuffix(n, ".yaml"); ok && manifest.ValidID(id) {
			ids = append(ids, id)
		}
	}
	return ids, nil
}

// infrastructureIDs are the ids of the catalog's infrastructure repos, sorted.
func (c *Catalog) infrastructureIDs(ctx context.Context) ([]string, error) {
	var ids []string
	after := ""
	for {
		svcs, err := c.store.List(ctx, store.ListQuery{After: after, Limit: listAllPage})
		if err != nil {
			return nil, storeErr(err)
		}
		for _, s := range svcs {
			if s.GetInfrastructure() != nil {
				ids = append(ids, strings.TrimPrefix(s.GetName(), servicePrefix))
			}
		}
		if len(svcs) < listAllPage {
			return ids, nil
		}
		after = svcs[len(svcs)-1].GetName()
	}
}

// waiving is the request's sentence on the repository's review, when it
// waives it.
func waiving(waives bool) string {
	if !waives {
		return ""
	}
	return "; while it holds, changes to this service's `main` still need a pull request and its required checks, but no approving review"
}
