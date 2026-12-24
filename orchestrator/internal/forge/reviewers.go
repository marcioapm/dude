package forge

// Who can be asked for a review, as GitHub's own picker offers them: before
// any words, the people GitHub suggests for the pull request (they changed
// these lines, or commented); with words, anyone who can be assigned in the
// repository, and the owner's teams — a GraphQL point or two of the token
// owner's 5,000 an hour.

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"
)

// Candidate is someone (or a team) a review can be asked of.
type Candidate struct {
	Kind string `json:"kind"` // user | team
	// A user's login, or a team's "org/slug": what RequestReviewers takes.
	Login     string `json:"login"`
	Name      string `json:"name,omitempty"`
	AvatarURL string `json:"avatarUrl,omitempty"`
	// Why GitHub suggests them: "commented" or "changed" (these files,
	// recently). Empty for one found by words.
	Reason string `json:"reason,omitempty"`
	// A team's size, when GitHub says.
	Members int `json:"members,omitempty"`
}

type gqlUser struct {
	Login     string `json:"login"`
	Name      string `json:"name"`
	AvatarURL string `json:"avatarUrl"`
}

// ReviewerCandidates lists who could be asked to review pull request
// `number` in `slug`: GitHub's suggestions when `words` is empty, else the
// repository's assignable users and the owner's teams matching them. With
// `number` 0 there is no pull request: only a search, for a setting that
// names reviewers for every pull request. The pull request's author is
// never offered.
func (g *GitHub) ReviewerCandidates(ctx context.Context, slug string, number int, words string) ([]Candidate, error) {
	owner, name, _ := strings.Cut(slug, "/")
	words = strings.TrimSpace(words)
	search := words != ""
	if !search && number == 0 {
		return []Candidate{}, nil
	}
	// The teams, beside the people: their own query, so whatever stops
	// GitHub giving them (a user owns the repository, a token without
	// read:org, a team hidden by SSO) is no teams, never no people.
	var teams []Candidate
	var wg sync.WaitGroup
	if search {
		wg.Go(func() { teams = g.teamCandidates(ctx, owner, words) })
	}
	const query = `query($owner:String!,$name:String!,$number:Int!,$pr:Boolean!,$suggest:Boolean!,$search:Boolean!,$q:String!){` +
		`repository(owner:$owner,name:$name){` +
		`pullRequest(number:$number)@include(if:$pr){author{login}` +
		`suggestedReviewers@include(if:$suggest){isCommenter reviewer{login name avatarUrl}}}` +
		`assignableUsers(first:20,query:$q)@include(if:$search){nodes{login name avatarUrl}}}}`
	var data struct {
		Repository *struct {
			PullRequest *struct {
				Author *struct {
					Login string `json:"login"`
				} `json:"author"`
				SuggestedReviewers []struct {
					IsCommenter bool     `json:"isCommenter"`
					Reviewer    *gqlUser `json:"reviewer"`
				} `json:"suggestedReviewers"`
			} `json:"pullRequest"`
			AssignableUsers *struct {
				Nodes []gqlUser `json:"nodes"`
			} `json:"assignableUsers"`
		} `json:"repository"`
	}
	errs, err := g.graphql(ctx, query, map[string]any{
		"owner": owner, "name": name, "number": number, "pr": number > 0, "suggest": !search, "search": search, "q": words,
	}, &data)
	wg.Wait()
	if err != nil {
		return nil, err
	}
	if len(errs) > 0 {
		return nil, &Error{Status: 422, Message: "GitHub would not list reviewers: " + errs[0].Message}
	}
	repo := data.Repository
	if repo == nil {
		return nil, &Error{Status: 404, Message: "GitHub could not find " + slug}
	}
	author := ""
	if pr := repo.PullRequest; pr != nil && pr.Author != nil {
		author = pr.Author.Login
	}
	list, seen := []Candidate{}, map[string]bool{}
	add := func(c Candidate) {
		key := strings.ToLower(c.Login)
		if c.Login == "" || seen[key] || strings.EqualFold(c.Login, author) {
			return
		}
		seen[key] = true
		list = append(list, c)
	}
	if pr := repo.PullRequest; pr != nil {
		for _, s := range pr.SuggestedReviewers {
			if s.Reviewer == nil {
				continue
			}
			reason := "changed"
			if s.IsCommenter {
				reason = "commented"
			}
			add(Candidate{Kind: "user", Login: s.Reviewer.Login, Name: s.Reviewer.Name, AvatarURL: s.Reviewer.AvatarURL, Reason: reason})
		}
	}
	if repo.AssignableUsers != nil {
		for _, u := range repo.AssignableUsers.Nodes {
			add(Candidate{Kind: "user", Login: u.Login, Name: u.Name, AvatarURL: u.AvatarURL})
		}
	}
	for _, t := range teams {
		add(t)
	}
	return list, nil
}

// teamCandidates is the owner's teams matching `words`, as "org/slug";
// none when GitHub will not say, whatever the reason.
func (g *GitHub) teamCandidates(ctx context.Context, owner, words string) []Candidate {
	const query = `query($owner:String!,$q:String!){organization(login:$owner){` +
		`teams(first:20,query:$q){nodes{slug name avatarUrl members{totalCount}}}}}`
	var data struct {
		Organization *struct {
			Teams struct {
				Nodes []*struct {
					Slug      string `json:"slug"`
					Name      string `json:"name"`
					AvatarURL string `json:"avatarUrl"`
					Members   struct {
						TotalCount int `json:"totalCount"`
					} `json:"members"`
				} `json:"nodes"`
			} `json:"teams"`
		} `json:"organization"`
	}
	if _, err := g.graphql(ctx, query, map[string]any{"owner": owner, "q": words}, &data); err != nil || data.Organization == nil {
		return nil
	}
	out := []Candidate{}
	for _, t := range data.Organization.Teams.Nodes {
		// A team GitHub would not show the token comes back null.
		if t != nil && t.Slug != "" {
			out = append(out, Candidate{Kind: "team", Login: owner + "/" + t.Slug, Name: t.Name, AvatarURL: t.AvatarURL, Members: t.Members.TotalCount})
		}
	}
	return out
}

// StaleReviews is who reviewed a pull request on a head older than its
// current one, as GitHub says now.
type StaleReviews struct {
	// The pull request's head as GitHub has it.
	Head string
	// The head branch and its repository ("o/r"), to check for PR head lag.
	Branch, BranchRepo string
	// Reviewers whose latest review is not on the requested commit and who
	// are not already asked, in first-review order. Excludes the author and
	// App accounts ("Bot", "<slug>[bot]"): GitHub refuses both, and review
	// Apps review every push unasked.
	Logins []string
}

// StaleReviewers finds reviewers whose latest review does not cover of
// (empty for GitHub's PR head). GitHub drops reviewers from
// requested_reviewers when they submit, so a new commit needs a new request.
func (g *GitHub) StaleReviewers(ctx context.Context, slug string, number int, of string) (StaleReviews, error) {
	var p ghPull
	if err := g.do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d", slug, number), nil, &p); err != nil {
		return StaleReviews{}, err
	}
	reviews, err := pages[ghReview](ctx, g, fmt.Sprintf("/repos/%s/pulls/%d/reviews", slug, number))
	if err != nil {
		return StaleReviews{}, err
	}
	if of == "" {
		of = p.Head.SHA
	}
	out := StaleReviews{Head: p.Head.SHA, Branch: p.Head.Ref, BranchRepo: slug, Logins: staleReviewers(p, reviews, of)}
	// A deleted fork has a null head repository; the base repository's
	// branch will not match dude's commit pushed to the fork.
	if p.Head.Repo != nil && p.Head.Repo.FullName != "" {
		out.BranchRepo = p.Head.Repo.FullName
	}
	return out, nil
}

func staleReviewers(p ghPull, reviews []ghReview, of string) []string {
	skip := map[string]bool{}
	if p.User != nil {
		skip[strings.ToLower(p.User.Login)] = true
	}
	for _, u := range p.RequestedReviewers {
		skip[strings.ToLower(u.Login)] = true
	}
	var order []string
	latest := map[string]ghReview{}
	for _, r := range reviews {
		// PENDING is a draft review its author has not submitted.
		if r.User == nil || r.State == "PENDING" {
			continue
		}
		key := strings.ToLower(r.User.Login)
		if skip[key] || r.User.Type == "Bot" || strings.HasSuffix(key, "[bot]") {
			continue
		}
		if _, seen := latest[key]; !seen {
			order = append(order, r.User.Login)
		}
		latest[key] = r
	}
	out := []string{}
	for _, l := range order {
		if latest[strings.ToLower(l)].CommitID != of {
			out = append(out, l)
		}
	}
	return out
}

// PendingReviewers is who a pull request is waiting on for a review now:
// logins, and teams as "org/slug" (only the repository owner's can be). A
// reviewer leaves the list when they submit.
func (g *GitHub) PendingReviewers(ctx context.Context, slug string, number int) ([]string, error) {
	var p ghPull
	if err := g.do(ctx, "GET", fmt.Sprintf("/repos/%s/pulls/%d", slug, number), nil, &p); err != nil {
		return nil, err
	}
	owner, _, _ := strings.Cut(slug, "/")
	out := []string{}
	for _, u := range p.RequestedReviewers {
		out = append(out, u.Login)
	}
	for _, t := range p.RequestedTeams {
		out = append(out, owner+"/"+t.Slug)
	}
	return out, nil
}

// SplitPending splits logins into those to ask and those pending already,
// the latter as GitHub writes them. Each once: GitHub ignores case.
func SplitPending(logins, pending []string) (ask, already []string) {
	for _, l := range logins {
		same := func(o string) bool { return strings.EqualFold(o, l) }
		if i := slices.IndexFunc(pending, same); i >= 0 {
			if !slices.Contains(already, pending[i]) {
				already = append(already, pending[i])
			}
		} else if !slices.ContainsFunc(ask, same) {
			ask = append(ask, l)
		}
	}
	return ask, already
}

// ReviewRequestedAt is when each reviewer (lower case, a team as
// "org/slug") was last asked for a review of a pull request, from its last
// 100 requests: one missing was asked before those, or GitHub did not say.
func (g *GitHub) ReviewRequestedAt(ctx context.Context, slug string, number int) (map[string]time.Time, error) {
	owner, name, _ := strings.Cut(slug, "/")
	const query = `query($owner:String!,$name:String!,$number:Int!){repository(owner:$owner,name:$name){` +
		`pullRequest(number:$number){timelineItems(last:100,itemTypes:[REVIEW_REQUESTED_EVENT]){nodes{` +
		`... on ReviewRequestedEvent{createdAt requestedReviewer{` +
		`... on User{login} ... on Bot{login} ... on Mannequin{login} ... on Team{combinedSlug}}}}}}}}`
	var data struct {
		Repository *struct {
			PullRequest *struct {
				TimelineItems struct {
					Nodes []struct {
						CreatedAt         time.Time `json:"createdAt"`
						RequestedReviewer *struct {
							Login        string `json:"login"`
							CombinedSlug string `json:"combinedSlug"`
						} `json:"requestedReviewer"`
					} `json:"nodes"`
				} `json:"timelineItems"`
			} `json:"pullRequest"`
		} `json:"repository"`
	}
	errs, err := g.graphql(ctx, query, map[string]any{"owner": owner, "name": name, "number": number}, &data)
	if err != nil {
		return nil, err
	}
	if data.Repository == nil || data.Repository.PullRequest == nil {
		if len(errs) > 0 {
			return nil, &Error{Status: 422, Message: "GitHub would not say when reviews were asked for: " + errs[0].Message}
		}
		return nil, &Error{Status: 404, Message: fmt.Sprintf("GitHub could not find %s#%d", slug, number)}
	}
	at := map[string]time.Time{}
	// Oldest first: the last request of each stands.
	for _, n := range data.Repository.PullRequest.TimelineItems.Nodes {
		if r := n.RequestedReviewer; r != nil {
			at[strings.ToLower(r.Login+r.CombinedSlug)] = n.CreatedAt
		}
	}
	return at, nil
}

// reviewerSlugs splits what RequestReviewers was given into users and the
// slugs of teams ("org/slug", as Candidate names a team). Only the
// repository owner's teams can review its pull requests: another owner's
// team (one saved in the settings, from another repository) is left out,
// rather than asking a same-named team here or failing the whole request.
func reviewerSlugs(slug string, logins []string) (users, teams []string) {
	users, teams = []string{}, []string{}
	for _, l := range logins {
		if OthersTeam(slug, l) {
			continue
		}
		if _, team, ok := strings.Cut(l, "/"); ok {
			teams = append(teams, team)
		} else {
			users = append(users, l)
		}
	}
	return users, teams
}

// OthersTeam says login is a team ("org/slug") of another owner than the
// repository slug's, which cannot review there: RequestReviewers leaves it
// out without a word, so who asks names it as refused.
func OthersTeam(slug, login string) bool {
	owner, _, _ := strings.Cut(slug, "/")
	org, _, team := strings.Cut(login, "/")
	return team && !strings.EqualFold(org, owner)
}
