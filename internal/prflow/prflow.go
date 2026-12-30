// Package prflow turns recommendations into validated Git changes: locate → group by file →
// patch → validate → (dry-run diff | commit, push, open PR). It depends only on interfaces.
package prflow

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/trikorai/trikor/internal/difflines"

	"github.com/trikorai/trikor/internal/domain"
	"github.com/trikorai/trikor/internal/repofs"
	"github.com/trikorai/trikor/internal/schema"
)

// Locator finds the Git source of a workload (nil, nil = not found).
type Locator interface {
	Locate(ctx context.Context, w domain.Workload) (*domain.SourceLocation, error)
}

// Patcher edits files for one format.
type Patcher interface {
	Supports(f domain.SourceFormat) bool
	Apply(repoDir string, loc domain.SourceLocation, rec domain.Recommendation) ([]string, error)
}

// Validator snapshots before/after and checks only target resources changed.
type Validator interface {
	Snapshot(ctx context.Context, repoDir string, loc domain.SourceLocation) ([]byte, error)
	Check(before, after []byte, loc domain.SourceLocation, rec domain.Recommendation) error
}

// Repo is a disposable working clone.
type Repo interface {
	Dir() string
	Checkout(ctx context.Context, branch, base string) error
	Diff(ctx context.Context, paths []string) (string, error)
	Reset(ctx context.Context) error
	Commit(ctx context.Context, msg string, paths []string) error
	// Push force-pushes only over expect (the tip RemoteTip read; "" = must not exist); moved
	// reports that the remote branch changed meanwhile, and nothing was pushed.
	Push(ctx context.Context, branch, expect string) (moved bool, err error)
	// RemoteTip returns the remote branch's tip ("" = no branch) and who else touched it ("" =
	// only trikor): a push would discard their commits.
	RemoteTip(ctx context.Context, branch string) (sha, who string, err error)
}

// OpenPR opens or updates a PR (deduped by marker) and returns its URL.
type OpenPR func(ctx context.Context, head, base, title, body, marker string, labels []string) (string, error)

// Explainer optionally rewrites the deterministic PR body. Nil means use Body as-is.
// Implementations must only rephrase recommender numbers; on failure return fallback.
type Explainer interface {
	PRBody(ctx context.Context, recs []domain.Recommendation, fallback string) (string, error)
}

// Group is one PR: every recommendation whose source is the same file/overlay.
type Group struct {
	Loc  domain.SourceLocation // shared file/format/strategy
	Recs []domain.Recommendation
	Locs []domain.SourceLocation // per-recommendation location (Helm YAML paths differ per workload)
	// Purpose is "" for rightsizing or PurposeRollback for a PR restoring values from before a
	// trikor PR (`trikor verify --rollback`). It changes the title, branch and id.
	Purpose string
	// Nodes estimates the nodes this PR alone frees; NodesAll, all current recommendations
	// together (internal/consolidate). nil = not computed: the body keeps its old row.
	Nodes, NodesAll *domain.Consolidation
}

// PurposeRollback marks a group that restores the values a regressed trikor PR replaced.
const PurposeRollback = "rollback"

// Skip is a workload that will not get a PR, with the reason.
type Skip struct {
	Workload domain.WorkloadRef
	Reason   string
}

// Plan locates every recommendation and groups them per source file (batch: per-file).
func Plan(ctx context.Context, l Locator, workloads []domain.Workload, recs []domain.Recommendation) ([]Group, []Skip) {
	byRef := map[domain.WorkloadRef]domain.Workload{}
	for _, w := range workloads {
		byRef[w.Ref] = w
	}
	var skips []Skip
	groups := map[string]*Group{}
	var order []string
	for _, r := range recs {
		w, ok := byRef[r.Workload]
		if !ok {
			skips = append(skips, Skip{r.Workload, "workload not in inventory"})
			continue
		}
		loc, err := l.Locate(ctx, w)
		switch {
		case err != nil:
			skips = append(skips, Skip{r.Workload, err.Error()})
			continue
		case loc == nil:
			skips = append(skips, Skip{r.Workload, "owner not found in Git"})
			continue
		}
		key := string(loc.Format) + ":" + loc.FilePath
		g, ok := groups[key]
		if !ok {
			g = &Group{Loc: *loc}
			groups[key] = g
			order = append(order, key)
		}
		g.Recs = append(g.Recs, r)
		g.Locs = append(g.Locs, *loc)
	}
	out := make([]Group, 0, len(order))
	for _, k := range order {
		out = append(out, *groups[k])
	}
	return out, skips
}

// Result reports what happened to one group.
type Result struct {
	Group  Group
	Branch string
	Title  string
	Diff   string // dry-run only
	Body   string // the PR body (also in a dry run), ending with the baseline marker
	PRURL  string // when a PR was opened/updated
	// Skipped says why nothing was pushed although the group is fine (a person changed the
	// branch). Not a failure: a scheduled run must not fail whenever someone touched a PR.
	Skipped string
	// Provenance (rollbacks): whether the restored values were checked against Git history.
	Provenance string
	Err        error
}

// Runner applies groups to a Repo. Open == nil means dry run.
type Runner struct {
	Repo      Repo
	Base      string
	Patchers  []Patcher
	Validator Validator
	Open      OpenPR
	Explain   Explainer // optional; nil keeps the deterministic Body
	// Assumptions behind the estimates (prices, policy), stated in every PR body.
	Assumptions schema.Assumptions
	// Now stamps the baseline; nil = time.Now.
	Now func() time.Time
	// RollbackRef is the original PR's head ref (refs/pull/N/head), where trikor's commit
	// survives a squash merge; "" = search the base branch's history.
	RollbackRef string

	tree *treeCheck // the clone's symlink check, once per Run
}

// treeCheck caches repofs.CheckTree for one Run: every group starts from the same base commit
// and trikor writes only regular files (repofs.WriteFile), so the result cannot change.
type treeCheck struct {
	once sync.Once
	err  error
}

// checkTree is repofs.CheckTree; a variable so tests can count calls.
var checkTree = repofs.CheckTree

// HistoryRepo is a Repo that can find trikor's original commit for a file (optional; without it
// a rollback says its values were not checked against Git).
type HistoryRepo interface {
	OriginalChange(ctx context.Context, ref, file string) (commit, diff string, err error)
}

// Run processes each group on its own branch; a failing group is reported and reset.
func (r Runner) Run(ctx context.Context, groups []Group) []Result {
	r.tree = &treeCheck{}
	out := make([]Result, 0, len(groups))
	for _, g := range groups {
		res := r.runGroup(ctx, g)
		if err := r.Repo.Reset(ctx); err != nil && res.Err == nil {
			res.Err = err
		}
		out = append(out, res)
	}
	return out
}

func (r Runner) runGroup(ctx context.Context, g Group) Result {
	id := GroupID(g)
	res := Result{Group: g, Branch: BranchName(g, id), Title: Title(g)}
	if err := r.Repo.Checkout(ctx, res.Branch, r.Base); err != nil {
		res.Err = err
		return res
	}
	p := r.patcherFor(g.Loc.Format)
	if p == nil {
		res.Err = fmt.Errorf("no patcher for format %q", g.Loc.Format)
		return res
	}
	var files []string // what the patchers wrote: the only files diffed and committed
	for i, rec := range g.Recs {
		wrote, err := r.applyOne(ctx, p, g.Locs[i], rec)
		if err != nil {
			res.Err = fmt.Errorf("%s: %w", rec.Workload, err)
			return res
		}
		files = append(files, wrote...)
	}
	slices.Sort(files)
	files = slices.Compact(files)
	if g.Purpose == PurposeRollback {
		if res.Provenance, res.Err = r.checkRollback(ctx, files); res.Err != nil {
			return res
		}
	}
	body := Body(g, id, r.Assumptions)
	if r.Explain != nil && r.Open != nil {
		if b, err := r.Explain.PRBody(ctx, g.Recs, body); err == nil && strings.TrimSpace(b) != "" {
			body = ensureMarker(b, id)
		}
	}
	if res.Provenance != "" {
		body += "\n**Rollback values:** " + res.Provenance + "\n"
	}
	// The baseline goes last, after any rewrite, so `trikor verify` can always read it back.
	if body, res.Err = withBaseline(body, g, id, r.now()); res.Err != nil {
		return res
	}
	res.Body = body
	if r.Open == nil {
		res.Diff, res.Err = r.Repo.Diff(ctx, files)
		return res
	}
	// The branch is rebuilt from the base and force-pushed: never over a person's commits,
	// neither ones already there nor ones pushed while this run worked (the lease).
	tip, who, err := r.Repo.RemoteTip(ctx, res.Branch)
	if err != nil {
		res.Err = err
		return res
	}
	if who != "" {
		res.Skipped = fmt.Sprintf("branch %s was changed by someone else (%s): not overwritten; merge or close its PR, or delete the branch, before trikor updates it", res.Branch, who)
		return res
	}
	if err := r.Repo.Commit(ctx, res.Title, files); err != nil {
		res.Err = err
		return res
	}
	moved, err := r.Repo.Push(ctx, res.Branch, tip)
	if err != nil {
		res.Err = err
		return res
	}
	if moved {
		res.Skipped = fmt.Sprintf("branch %s changed on the remote while trikor ran: not overwritten; the next run will see who changed it", res.Branch)
		return res
	}
	res.PRURL, res.Err = r.Open(ctx, res.Branch, r.Base, res.Title, body, Marker(id), Labels(g))
	return res
}

func (r Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

// withBaseline appends the trikor.baseline/v1 marker: what the PR changes and the evidence.
func withBaseline(body string, g Group, id string, now time.Time) (string, error) {
	m, err := schema.BaselineMarker(schema.NewBaseline(id, g.Recs, now))
	if err != nil {
		return "", err
	}
	return strings.TrimRight(body, "\n") + "\n\n" + m + "\n", nil
}

// applyOne patches one workload and validates the render; it returns the files written.
func (r Runner) applyOne(ctx context.Context, p Patcher, loc domain.SourceLocation, rec domain.Recommendation) ([]string, error) {
	if !filepath.IsLocal(loc.FilePath) {
		return nil, fmt.Errorf("location %q is outside the repository", loc.FilePath)
	}
	if err := r.insideRepo(loc); err != nil {
		return nil, err
	}
	before, err := r.Validator.Snapshot(ctx, r.Repo.Dir(), loc)
	if err != nil {
		return nil, fmt.Errorf("render before: %w", err)
	}
	wrote, err := p.Apply(r.Repo.Dir(), loc, rec)
	if err != nil {
		return nil, fmt.Errorf("patch: %w", err)
	}
	after, err := r.Validator.Snapshot(ctx, r.Repo.Dir(), loc)
	if err != nil {
		return nil, fmt.Errorf("render after: %w", err)
	}
	if err := r.Validator.Check(before, after, loc, rec); err != nil {
		return nil, fmt.Errorf("validation failed, refusing to open a PR: %w", err)
	}
	return wrote, nil
}

func (r Runner) patcherFor(f domain.SourceFormat) Patcher {
	for _, p := range r.Patchers {
		if p.Supports(f) {
			return p
		}
	}
	return nil
}

// GroupID is a stable hash of the file and its workloads; it dedupes PRs across runs.
func GroupID(g Group) string {
	refs := make([]string, 0, len(g.Recs))
	for _, r := range g.Recs {
		refs = append(refs, r.Workload.String())
	}
	slices.Sort(refs)
	key := g.Loc.FilePath + "\n" + strings.Join(refs, "\n")
	if g.Purpose != "" {
		key = g.Purpose + "\n" + key // a rollback never reuses the original PR's id or branch
	}
	sum := sha256.Sum256([]byte(key))
	return hex.EncodeToString(sum[:])[:12]
}

// Marker is the hidden dedupe marker placed in the PR body.
func Marker(id string) string { return "<!-- trikor:id=" + id + " -->" }

// ensureMarker appends the dedupe marker if an explainer dropped it.
func ensureMarker(body, id string) string {
	m := Marker(id)
	if strings.Contains(body, m) {
		return body
	}
	return strings.TrimRight(body, "\n") + "\n\n" + m + "\n"
}

var unsafeBranch = regexp.MustCompile(`[^a-z0-9-]+`)

// BranchName is trikor/<namespace>-<name>-<id6> (single workload) or trikor/<path>-<id6>.
func BranchName(g Group, id string) string {
	slug := strings.ReplaceAll(g.Loc.FilePath, "/", "-")
	if len(g.Recs) == 1 {
		slug = g.Recs[0].Workload.Namespace + "-" + g.Recs[0].Workload.Name
	}
	slug = strings.Trim(unsafeBranch.ReplaceAllString(strings.ToLower(slug), "-"), "-")
	if len(slug) > 50 {
		slug = strings.TrimRight(slug[:50], "-")
	}
	if g.Purpose != "" {
		slug = g.Purpose + "-" + slug
	}
	return "trikor/" + slug + "-" + id[:6]
}

// Labels for the PR: trikor, cost-optimization, and the lowest confidence in the group.
func Labels(g Group) []string {
	conf := domain.High
	for _, r := range g.Recs {
		if r.Confidence == domain.Low || (r.Confidence == domain.Medium && conf == domain.High) {
			conf = r.Confidence
		}
	}
	if g.Purpose == PurposeRollback {
		return []string{"trikor", "rollback"}
	}
	return []string{"trikor", "cost-optimization", "confidence:" + string(conf)}
}

// insideRepo refuses a location whose file, or a chart dir or values file it renders, resolves
// outside the clone through a symlink: patchers write through the path, even in a dry run.
func (r Runner) insideRepo(loc domain.SourceLocation) error {
	dir := r.Repo.Dir()
	paths := []string{loc.FilePath}
	if c := loc.Chart; c != nil {
		if c.Dir != "" {
			paths = append(paths, c.Dir)
		}
		paths = append(paths, c.ValueFiles...)
	}
	for _, p := range paths {
		if err := repofs.Check(dir, p); err != nil {
			return fmt.Errorf("location %q: %w", loc.FilePath, err)
		}
	}
	if loc.Format == domain.Kustomize {
		// kubectl kustomize follows symlinks, and bases can be anywhere in the repo.
		tc := r.tree
		if tc == nil {
			tc = &treeCheck{} // a Runner used without Run
		}
		tc.once.Do(func() { tc.err = checkTree(dir) })
		if err := tc.err; err != nil {
			return fmt.Errorf("location %q: the repository has a %w", loc.FilePath, err)
		}
	}
	return nil
}

// checkRollback compares the rollback's diff with trikor's original commit for each file: it must
// only undo what that commit changed, line for line. The values come from the original PR's description, which
// anyone with access to that PR can edit, so a mismatch refuses the rollback.
func (r Runner) checkRollback(ctx context.Context, files []string) (string, error) {
	h, ok := r.Repo.(HistoryRepo)
	if !ok {
		return notChecked("this repository has no readable history"), nil
	}
	var checked []string
	for _, f := range files {
		commit, origDiff, err := h.OriginalChange(ctx, r.RollbackRef, f)
		if err != nil {
			return "", fmt.Errorf("rollback %s: %w", f, err)
		}
		if commit == "" {
			return notChecked(fmt.Sprintf("no trikor commit changed %s on the base branch (squash-merged? pass --pr N)", f)), nil
		}
		diff, err := r.Repo.Diff(ctx, []string{f})
		if err != nil {
			return "", err
		}
		// After trikor's commit the file is that commit's result, so both diffs describe the same
		// file: each rollback block must reverse an original block at the same line, with the
		// same text and indentation. That pins every value to its workload, container and field.
		undo, orig := difflines.Blocks(diff, difflines.Old), difflines.Blocks(origDiff, difflines.New)
		if !difflines.Undoes(undo, orig) {
			return "", fmt.Errorf("rollback of %s does not undo trikor's commit %.12s line for line: refusing; the original PR's description may have been edited, or the file changed since", f, commit)
		}
		how := "exactly what"
		if len(undo) < len(orig) {
			how = "only part of what (the regressed workloads)"
		}
		checked = append(checked, fmt.Sprintf("undoes %s trikor's commit %.12s changed in %s", how, commit, f))
	}
	return "checked against Git: " + strings.Join(checked, "; "), nil
}

func notChecked(why string) string {
	return "not checked against Git: " + why + ". The values come from the original PR's description; compare them with that PR's diff before merging."
}
