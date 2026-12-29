package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/ssm"
)

// The Neon part of a deploy, a destroy, a reconnect plan and an import.
//
// A deploy of an env with Neon runs in two Terraform steps in one root and
// one state. Step 1 is a targeted plan and apply of the project and databases
// meroku creates (module.neon); it needs the Neon token only, because the
// postgresql providers are pruned from a plan targeted at module.neon. Step 2
// is the full plan and apply; the postgresql providers are configured from
// the ephemeral TF_VAR_neon_pg_credentials, which meroku fills from the Neon
// API between the two steps and hands to terraform processes only.

const (
	neonStep1Title = "Neon — step 1 of 2: project and databases"
	neonStep2Title = "Step 2 of 2: everything else"
)

// errNeonStopped is a Neon run that stopped on purpose with nothing more to
// report: the message was printed, or the user cancelled.
var errNeonStopped = errors.New("neon: deploy stopped")

// neonDeployOptions shape prepareNeonForDeploy.
type neonDeployOptions struct {
	// Interactive allows prompts (the V-N29 "create it again" question).
	Interactive bool
	// NoAWS limits step 2 to the Neon addresses and skips every SSM check.
	NoAWS bool
	// ListSSM overrides the SSM lister built from the env's AWS profile.
	ListSSM ssmLister
	// Step1 runs step 1; nil is runNeonStep1.
	Step1 func(ctx context.Context, target handoffTarget, opts planStepOptions) (neonStep1Outcome, error)
}

// neonStep1Outcome is what step 1 did.
type neonStep1Outcome struct {
	// NoChanges: the targeted plan had nothing to do, and nothing was shown.
	NoChanges bool
	// Applied: the plan was shown and applied without errors.
	Applied bool
}

// NeonDeployResult is what step 2 needs.
type NeonDeployResult struct {
	// Step2Targets limit step 2 (NoAWS only); nil means the whole root.
	Step2Targets []string
	// Step2Title names step 2 when step 1 applied changes.
	Step2Title string
	// Kept is the Kept report after the releases.
	Kept []string
	// Cleanup deletes the deploy-time files; call it when step 2 returns.
	Cleanup func()
}

// neonEnvName is the env's name: as selected, else from the YAML.
func neonEnvName(t handoffTarget) string {
	if t.EnvName != "" {
		return t.EnvName
	}
	return t.Env.Env
}

// neonEnvDir is env/<env> under the target's project root.
func neonEnvDir(t handoffTarget) string {
	return filepath.Join(t.ProjectRoot, "env", neonEnvName(t))
}

// isNeonRun reports whether a deploy or destroy of env needs a Neon session:
// the YAML has `neon:`, or the lock file says Neon state may exist.
func isNeonRun(env Env, envDir string) bool {
	return env.Neon != nil || neonStateMayExist(envDir)
}

// terraformOutputRunner runs terraform through newTerraformCmd and returns
// stdout. A failure carries the last lines of stderr, redacted.
func terraformOutputRunner(ctx context.Context, purpose tfPurpose, dir string, args ...string) ([]byte, error) {
	cmd, err := newTerraformCmd(ctx, purpose, dir, args...)
	if err != nil {
		return nil, err
	}
	var stderr strings.Builder
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	if err != nil {
		name := "terraform"
		if len(args) > 0 {
			name += " " + args[0]
		}
		if tail := strings.TrimSpace(lastLines(withoutCredentials(stderr.String()), 8)); tail != "" {
			return out, fmt.Errorf("%s: %w\n%s", name, err, redactSecrets(tail))
		}
		return out, fmt.Errorf("%s: %w", name, err)
	}
	return out, nil
}

// neonReleaseJob is one release of Neon objects from Terraform state: nothing
// is deleted in Neon.
type neonReleaseJob struct {
	Root    string // project root, which holds the Kept file
	EnvName string
	Dir     string
	// Env names the state. Without a state bucket there is no lock to take.
	Env       Env
	Kept      []NeonKeptEntry
	Addresses []string
	// View is the state that Kept and Addresses were computed from, and Read
	// its serial and lineage. ReadErr is why those could not be read.
	View    NeonStateView
	Read    stateVersionRead
	ReadErr error
	// Claim is stageRunner.Claim. The first change is the record of what is
	// kept.
	Claim func(change func() error) error
}

// due reports whether there is anything to release.
func (j neonReleaseJob) due() bool { return len(j.Addresses) > 0 || len(j.Kept) > 0 }

// errStateChanged is a state that is not the one a decision was made from.
var errStateChanged = errors.New("the Terraform state changed while meroku was working from it")

// releaseNeonObjects does job while meroku holds the state lock, and only if
// the state is still the one the job was computed from.
func releaseNeonObjects(ctx context.Context, out io.Writer, tf terraformRunner, job neonReleaseJob) error {
	if !job.due() {
		return nil
	}
	if job.Env.StateBucket == "" || job.Env.StateFile == "" || len(job.Addresses) == 0 || initialisedElsewhere(job.Dir) {
		return job.release(ctx, out, tf)
	}
	if job.ReadErr != nil {
		return fmt.Errorf("%w; nothing was released from Terraform state", job.ReadErr)
	}
	e := job.Env
	if e.Env == "" {
		e.Env = job.EnvName
	}
	return withStateLock(ctx, e, neonLockOperation, out, func(ctx context.Context) error {
		_, now, err := readStateObjectNow(ctx, e)
		if err != nil {
			return fmt.Errorf("%w; nothing was released from Terraform state", err)
		}
		if now.Exists != job.Read.Exists || now.Serial != job.Read.Serial || now.Lineage != job.Read.Lineage {
			return fmt.Errorf("%w: it was at serial %d and is now at serial %d. Nothing was released. Run it again",
				errStateChanged, job.Read.Serial, now.Serial)
		}
		// Removing an address with -lock=false needs a backend that cannot
		// change meanwhile: a private copy of the record of init.
		if err := terraformUpgradeInitialisedBackend(job.Dir, e); err != nil {
			return err
		}
		dataDir, err := terraformUpgradePushDataDir(job.Dir, e)
		if err != nil {
			return err
		}
		defer os.RemoveAll(dataDir)
		if err := job.release(withTerraformDataDir(ctx, dataDir), out, tf, "-lock=false"); err != nil {
			return err
		}

		data, after, err := readStateObjectNow(ctx, e)
		if err != nil {
			return fmt.Errorf("the Neon objects were released, but the state could not be read afterwards: %w", err)
		}
		left, err := terraformStateAddresses(data)
		if err != nil {
			return fmt.Errorf("the Neon objects were released, but the state could not be read afterwards: %w", err)
		}
		if after.Lineage != now.Lineage {
			return fmt.Errorf("%w: another state replaced it during the release", errStateChanged)
		}
		for _, a := range job.Addresses {
			if left[a] {
				return errors.Join(
					fmt.Errorf("terraform state rm reported success, but %s is still in state", a),
					job.forgetKept(job.Kept, left))
			}
		}
		return nil
	})
}

// release records the kept objects first, then removes the addresses from
// state. A failed Kept write releases nothing, and a failed removal takes the
// entries out of the Kept file again.
func (j neonReleaseJob) release(ctx context.Context, out io.Writer, tf terraformRunner, flags ...string) error {
	var before []NeonKeptEntry
	record := func() (err error) {
		if before, err = loadNeonKept(j.Root, j.EnvName); err == nil {
			err = recordNeonKept(j.Root, j.EnvName, j.Kept)
		}
		if err != nil {
			return fmt.Errorf("%w; nothing was released from Terraform state", err)
		}
		return nil
	}
	claim := j.Claim
	if claim == nil {
		claim = func(change func() error) error { return change() }
	}
	if err := claim(record); err != nil {
		return err
	}
	if len(j.Addresses) > 0 {
		args := append(append([]string{"state", "rm"}, flags...), j.Addresses...)
		if _, err := tf(ctx, tfState, j.Dir, args...); err != nil {
			err = fmt.Errorf("neon: releasing %d addresses from Terraform state failed: %w", len(j.Addresses), err)
			return errors.Join(err, j.undoKept(ctx, tf, before))
		}
		fmt.Fprintln(out, "🔓 Released from Terraform state (nothing is deleted in Neon):")
		for _, a := range j.Addresses {
			fmt.Fprintf(out, "   %s\n", a)
		}
	}
	for _, l := range neonKeptReport(j.Kept) {
		fmt.Fprintln(out, l)
	}
	return nil
}

// undoKept takes the entries this release added to the Kept file out again,
// for every object that is still in state. When state cannot be read they stay;
// the next deploy or destroy checks them against state.
func (j neonReleaseJob) undoKept(ctx context.Context, tf terraformRunner, before []NeonKeptEntry) error {
	known := map[string]bool{}
	for _, e := range before {
		known[neonKeptKey(e)] = true
	}
	var added []NeonKeptEntry
	for _, e := range j.Kept {
		if !known[neonKeptKey(e)] {
			added = append(added, e)
		}
	}
	if len(added) == 0 {
		return nil
	}
	// The failure may be a cancelled context; this read has to run anyway.
	readCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), terraformStateReadTimeout)
	defer cancel()
	list, err := tf(readCtx, tfState, j.Dir, "state", "list")
	if err != nil {
		return fmt.Errorf("the state could not be read afterwards, so the Kept list may name objects that Terraform still manages: %w", err)
	}
	inState := map[string]bool{}
	for _, line := range strings.Split(string(list), "\n") {
		inState[strings.TrimSpace(line)] = true
	}
	return j.forgetKept(added, inState)
}

// forgetKept removes from the Kept file those of entries whose object is among
// the addresses in state.
func (j neonReleaseJob) forgetKept(entries []NeonKeptEntry, inState map[string]bool) error {
	drop := map[string]bool{}
	for _, e := range entries {
		if neonKeptInState(j.View, inState, e) {
			drop[neonKeptKey(e)] = true
		}
	}
	if len(drop) == 0 {
		return nil
	}
	current, err := loadNeonKept(j.Root, j.EnvName)
	if err != nil {
		return err
	}
	var keep []NeonKeptEntry
	for _, e := range current {
		if !drop[neonKeptKey(e)] {
			keep = append(keep, e)
		}
	}
	return saveNeonKept(j.Root, j.EnvName, keep)
}

// neonRelease is a release without a state lock.
func neonRelease(ctx context.Context, out io.Writer, tf terraformRunner, projectRoot, env, dir string, kept []NeonKeptEntry, addresses []string) error {
	return releaseNeonObjects(ctx, out, tf, neonReleaseJob{Root: projectRoot, EnvName: env, Dir: dir, Kept: kept, Addresses: addresses})
}

// initialisedElsewhere reports a directory whose init recorded another kind of
// backend than S3, as an override file makes it. meroku cannot lock that state;
// Terraform does.
func initialisedElsewhere(dir string) bool {
	data, err := os.ReadFile(filepath.Join(dir, ".terraform", "terraform.tfstate"))
	if err != nil {
		return false
	}
	doc := parseSavedBackend(data)
	return doc.found && doc.typ != "s3"
}

// readStateObjectNow reads e's state object with a time limit.
func readStateObjectNow(ctx context.Context, e Env) ([]byte, stateVersionRead, error) {
	ctx, cancel := context.WithTimeout(ctx, terraformStateReadTimeout)
	defer cancel()
	return readTerraformStateObject(ctx, e)
}

// neonProblemsError is the deploy-time rule failures as one error.
func neonProblemsError(problems []string) error {
	return &neonProblemsFound{Problems: problems}
}

func neonSortedUnique(in []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range in {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	sort.Strings(out)
	return out
}

// newNeonSSMLister lists SSM parameter names under a path, recursively, with
// the env's AWS profile and region. Values are never read.
func newNeonSSMLister(env Env) ssmLister {
	return func(ctx context.Context, path string) ([]string, error) {
		cfg, err := terraformAWSIdentityFor(env).loadConfig(ctx)
		if err != nil {
			return nil, err
		}
		client := ssm.NewFromConfig(cfg)
		var names []string
		p := ssm.NewGetParametersByPathPaginator(client, &ssm.GetParametersByPathInput{
			Path:           aws.String(path),
			Recursive:      aws.Bool(true),
			WithDecryption: aws.Bool(false),
		})
		for p.HasMorePages() {
			page, err := p.NextPage(ctx)
			if err != nil {
				return nil, err
			}
			for _, prm := range page.Parameters {
				if prm.Name != nil {
					names = append(names, *prm.Name)
				}
			}
		}
		return names, nil
	}
}

// neonSessionToken is the session's token, or "" when it has none.
func neonSessionToken(s *neonSession) string {
	if s == nil {
		return ""
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode != sessionToken {
		return ""
	}
	return s.tok.Value
}

// neonSessionDegraded reports whether s is a destroy without a Neon login.
func neonSessionDegraded(s *neonSession) bool {
	if s == nil {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.mode == sessionDegraded
}

// beginNeonRunSession resolves the Neon token for env and makes it the
// active session. clear empties the holder; call it on every return.
func beginNeonRunSession(ctx context.Context, env Env, interactive bool) (*neonSession, func(), error) {
	tok, err := ensureNeonSession(ctx, env, interactive)
	if err != nil {
		return nil, func() {}, err
	}
	sess, clear := beginNeonSession(tok, neonTokenRefresher(defaultNeonAuthDeps()))
	return sess, clear, nil
}

// ---------------------------------------------------------------------------
// Deploy
// ---------------------------------------------------------------------------

// Phases of a Neon release: before the projects and databases are planned,
// after they are applied, and before a destroy.
const (
	neonReleaseBeforeProjects = "before_projects"
	neonReleaseAfterProjects  = "after_projects"
	neonReleaseForDestroy     = "destroy"
)

// neonRun is what the parts of a Neon deploy or destroy work with.
type neonRun struct {
	Root    string // project root
	EnvName string
	Dir     string // env/<env>
	Env     Env
	API     neonAPI
	TF      terraformRunner
	Sess    *neonSession
	// ListSSM lists the parameters a database_url could clash with. Nil skips
	// that check.
	ListSSM ssmLister
	// StateEnv names the state in S3. Empty, a release leaves the locking to
	// Terraform.
	StateEnv Env
}

// neonDue is what one phase found in state and in Neon.
type neonDue struct {
	Release neonReleaseJob
	State   NeonStateView
	// Pre is empty after the projects, and Post is empty before them.
	Pre, Post NeonResolution
}

// neonProblemsFound are the rules that stopped a Neon run before it changed
// anything.
type neonProblemsFound struct{ Problems []string }

func (e *neonProblemsFound) Error() string {
	return "neon: stopped before anything was changed:\n  " + strings.Join(e.Problems, "\n  ")
}

// due works out what phase has to release. It changes nothing in AWS, Neon or
// state. From the Kept file it drops the entries whose object is in state.
func (r neonRun) due(ctx context.Context, phase string) (neonDue, error) {
	due := neonDue{Release: neonReleaseJob{Root: r.Root, EnvName: r.EnvName, Dir: r.Dir, Env: r.StateEnv}}
	job := &due.Release
	if r.StateEnv.StateBucket != "" && r.StateEnv.StateFile != "" && !initialisedElsewhere(r.Dir) {
		// Read first: a change after this shows as another serial under the
		// lock.
		_, job.Read, job.ReadErr = readStateObjectNow(ctx, r.StateEnv)
	}
	st, err := readNeonState(ctx, r.TF, r.Dir)
	if err != nil {
		return due, err
	}
	due.State, job.View = st, st

	resolve := func(env Env, listSSM ssmLister, phase neonPhase) (NeonResolution, error) {
		res, err := resolveNeon(ctx, r.API, listSSM, env, st, phase)
		if err == nil && len(res.Problems) > 0 {
			err = &neonProblemsFound{Problems: res.Problems}
		}
		return res, err
	}
	switch phase {
	case neonReleaseBeforeProjects:
		if due.Pre, err = resolve(r.Env, r.ListSSM, neonPhasePre); err != nil {
			return due, err
		}
	case neonReleaseAfterProjects:
		if due.Post, err = resolve(r.Env, nil, neonPhasePost); err != nil {
			return due, err
		}
	case neonReleaseForDestroy:
		if neonSessionDegraded(r.Sess) {
			job.Addresses = neonSortedUnique(neonReleaseSet(st, func(string) bool { return true }))
			job.Kept = neonKeptAllCreated(st)
			for _, alias := range neonSortedConnections(st) {
				job.Kept = append(job.Kept, neonKeptRoles(st, st.Connections[alias], NeonProjectInfo{})...)
			}
			return due, nil
		}
		// The env as state knows it: no YAML is read.
		env := Env{Project: r.Env.Project, Env: r.EnvName}
		if due.Pre, err = resolve(env, nil, neonPhasePre); err != nil {
			return due, err
		}
		if due.Post, err = resolve(env, nil, neonPhasePost); err != nil {
			return due, err
		}
	default:
		return due, fmt.Errorf("neon: there is no release phase %q", phase)
	}
	job.Addresses = neonSortedUnique(append(append([]string{}, due.Pre.Releases...), due.Post.Releases...))
	job.Kept = append(append([]NeonKeptEntry{}, due.Pre.KeptAdd...), due.Post.KeptAdd...)
	return due, nil
}

// pruneKept takes the entries out of the Kept file whose object is in state
// again or was never released from it, and with an API those that are gone from
// Neon or in use.
func (r neonRun) pruneKept(ctx context.Context, st NeonStateView, api neonAPI) {
	entries, err := loadNeonKept(r.Root, r.EnvName)
	if err != nil || len(entries) == 0 {
		return
	}
	pruned := neonKeptNotInState(st, st.Managed, entries)
	if api != nil {
		pruned = pruneNeonKept(ctx, api, &r.Env, pruned)
	}
	if len(pruned) == len(entries) {
		return
	}
	if err := saveNeonKept(r.Root, r.EnvName, pruned); err != nil {
		fmt.Printf("⚠️  %v\n", err)
	}
}

// keepLeavingConnections writes the provider configuration of the connections
// that left the YAML. Their objects stay in state until step 2 drops the
// roles, and Terraform plans nothing, not even step 1's targeted plan, while
// state holds objects whose provider configuration is gone.
func (r neonRun) keepLeavingConnections(ctx context.Context, st NeonStateView, out io.Writer) (remove func(), err error) {
	remove = func() { _ = removeNeonDeployFiles(r.Dir) }
	leaving, err := neonLeavingConnections(r.Env, st)
	if err != nil || len(leaving) == 0 {
		return remove, err
	}
	mainTF, err := os.ReadFile(filepath.Join(r.Dir, "main.tf"))
	if err != nil {
		return remove, fmt.Errorf("neon: reading main.tf: %w", err)
	}
	if remove, err = writeNeonRetiredFiles(r.Dir, leaving, nil, mainTF); err != nil {
		return remove, err
	}
	return remove, initIfLockIncompleteWith(ctx, r.Dir, out, r.TF)
}

// provideForDeploy gives the session the credentials of step 2 and writes the
// files its plan needs.
func (r neonRun) provideForDeploy(ctx context.Context, post NeonResolution, out io.Writer) (remove func(), err error) {
	remove = func() { _ = removeNeonDeployFiles(r.Dir) }
	creds, err := neonCredentialsJSON(post.Credentials)
	if err != nil {
		return remove, err
	}
	r.Sess.SetCredentials(creds)

	mainTF, err := os.ReadFile(filepath.Join(r.Dir, "main.tf"))
	if err != nil {
		return remove, fmt.Errorf("neon: reading main.tf: %w", err)
	}
	if remove, err = writeNeonRetiredFiles(r.Dir, post.Retired, post.SSMExclude, mainTF); err != nil {
		return remove, err
	}
	return remove, initIfLockIncompleteWith(ctx, r.Dir, out, r.TF)
}

// provideForDestroy writes the files for the connections main.tf does not have
// and gives the session the credentials of every connection.
func (r neonRun) provideForDestroy(ctx context.Context, post NeonResolution, out io.Writer) (remove func(), err error) {
	remove = func() { _ = removeNeonDeployFiles(r.Dir) }
	mainTF, err := os.ReadFile(filepath.Join(r.Dir, "main.tf"))
	if err != nil {
		return remove, fmt.Errorf("neon: reading main.tf: %w", err)
	}
	inMain := neonMainTFModules(mainTF)
	var outside []NeonConnectionState
	for _, c := range post.Retired {
		if !inMain["neon_access_"+c.Alias] {
			outside = append(outside, c)
		}
	}
	if remove, err = writeNeonRetiredFiles(r.Dir, outside, nil, mainTF); err != nil {
		return remove, err
	}
	if err := initIfLockIncompleteWith(ctx, r.Dir, out, r.TF); err != nil {
		return remove, err
	}
	if neonSessionDegraded(r.Sess) {
		return remove, nil
	}
	creds, err := neonCredentialsJSON(post.Credentials)
	if err != nil {
		return remove, err
	}
	r.Sess.SetCredentials(creds)
	return remove, nil
}

// connections are the connections whose credentials post resolved, without the
// credentials.
func (r neonRun) connections(post NeonResolution) ([]NeonConnectionState, error) {
	out := append([]NeonConnectionState(nil), post.Retired...)
	d, err := neonDesiredFromEnv(r.Env)
	if err != nil || d == nil {
		return out, err
	}
	for _, alias := range neonSortedDesired(d) {
		out = append(out, NeonConnectionState{Alias: alias, Database: d.connections[alias].Database,
			ProjectID: post.ProjectID, BranchID: post.DefaultBranchID, AdminRole: d.neon.OwnerRole})
	}
	return out, nil
}

// useConnections gives the session the credentials of conns, asked from Neon
// now.
func (r neonRun) useConnections(ctx context.Context, conns []NeonConnectionState) error {
	lk := newNeonLookups(r.API)
	var probs neonProblems
	creds := map[string]PGCredential{}
	d, err := neonDesiredFromEnv(r.Env)
	if err != nil {
		return err
	}
	for _, c := range conns {
		info, found, err := lk.project(ctx, c.ProjectID)
		if err != nil {
			return err
		}
		if !found {
			probs.add("V-N21", "neon.project_id", fmt.Sprintf("project %s does not exist in Neon, or this login cannot see it", c.ProjectID),
				"check the Neon login")
			continue
		}
		admin := c.AdminRole
		if admin == "" {
			admin = neonDefaultOwnerRole
		}
		version := strconv.Itoa(info.PGVersion)
		if d != nil {
			if _, ok := d.connections[c.Alias]; ok {
				version = strconv.Itoa(neonPGVersion(d.neon))
			}
		}
		cred, ok, err := neonCredential(ctx, lk, &probs, c.ProjectID, c.BranchID, admin, version)
		if err != nil {
			return err
		}
		if ok {
			creds[c.Database] = cred
		}
	}
	if probs.any() {
		return &neonProblemsFound{Problems: probs.strings()}
	}
	data, err := neonCredentialsJSON(creds)
	if err != nil {
		return err
	}
	r.Sess.SetCredentials(data)
	return nil
}

// prepareNeonForDeploy runs everything between init and step 2: the Kept
// file is pruned, YAML, state and Neon are reconciled (pre), released
// objects are recorded and released, step 1 runs, state is read again and
// reconciled (post), dropped connections are recorded and released, the
// credentials go into the session, the deploy-time files are written and the
// lock is checked. On success the caller runs step 2 and then
// result.Cleanup.
func prepareNeonForDeploy(ctx context.Context, target handoffTarget, api neonAPI, tf terraformRunner, sess *neonSession, opts neonDeployOptions) (NeonDeployResult, error) {
	envName := neonEnvName(target)
	root := target.ProjectRoot
	envDir := neonEnvDir(target)
	env := target.Env
	result := NeonDeployResult{Cleanup: func() { _ = removeNeonDeployFiles(envDir) }}
	if sess == nil || api == nil {
		return result, errors.New("neon: the deploy needs a Neon login")
	}

	if err := removeNeonDeployFiles(envDir); err != nil {
		return result, fmt.Errorf("neon: removing old deploy-time files: %w", err)
	}

	run := neonRun{Root: root, EnvName: envName, Dir: envDir, Env: env, API: api, TF: tf, Sess: sess}
	if !opts.NoAWS {
		run.StateEnv = env
		if run.ListSSM = opts.ListSSM; run.ListSSM == nil {
			run.ListSSM = newNeonSSMLister(env)
		}
	}
	p := &preparedEnv{Root: root, Name: envName, Dir: envDir, Env: env, out: os.Stdout, neon: &run}

	before, err := run.due(ctx, neonReleaseBeforeProjects)
	if err != nil {
		return result, err
	}
	run.pruneKept(ctx, before.State, api)
	pre := before.Pre
	for _, n := range pre.Notices {
		fmt.Printf("ℹ️  %s\n", n)
	}

	if len(pre.OutOfBand) > 0 {
		what := strings.Join(pre.OutOfBand, ", ")
		if !opts.Interactive {
			return result, &neonDeletedOutsideError{Objects: pre.OutOfBand, EnvName: envName}
		}
		choice := neonAuthPrompt(
			fmt.Sprintf("⚠️  %s was created by meroku but has been deleted outside it.", what),
			[]string{"Create it again (empty)", "Cancel"})
		if choice != 0 {
			return result, errNeonStopped
		}
		before.Release.Addresses = neonSortedUnique(append(before.Release.Addresses, pre.OutOfBandReleases...))
	}
	releases := before.Release.Addresses
	if err := applyStage(ctx, p, neonReleaseStage(neonReleaseBeforeProjects, before.Release), stageRunner{}); err != nil {
		return result, err
	}

	remove, err := run.keepLeavingConnections(ctx, before.State, os.Stdout)
	result.Cleanup = remove
	if err != nil {
		return result, err
	}

	if targets := expectedNeonAddresses(env.Neon); len(targets) > 0 {
		step1 := opts.Step1
		if step1 == nil {
			step1 = runNeonStep1
		}
		var outcome neonStep1Outcome
		err := applyStage(ctx, p, stage{Name: stageNeonProjects, Targets: targets}, stageRunner{Terraform: func(ctx context.Context, o planOptions) (err error) {
			outcome, err = step1(ctx, target, planStepOptions{
				Targets:  o.Targets,
				PlanFile: neonStep1PlanFile,
				Title:    neonStep1Title,
				Dir:      o.Dir,
			})
			return err
		}})
		if err != nil {
			neonPrintStep1Stop(releases, pre.KeptAdd)
			return result, err
		}
		if !outcome.NoChanges && !outcome.Applied {
			fmt.Println("\nNeon step 1 was not applied.")
			neonPrintStep1Stop(releases, pre.KeptAdd)
			return result, errNeonStopped
		}
		if outcome.Applied {
			result.Step2Title = neonStep2Title
		}
	}

	after, err := run.due(ctx, neonReleaseAfterProjects)
	if err != nil {
		return result, err
	}
	post := after.Post
	if len(post.Dropped) > 0 {
		fmt.Println("ℹ️  The database of these Neon connections is gone; their roles are recorded as kept:")
		for _, c := range post.Dropped {
			fmt.Printf("   %s (%s)\n", neonAccessModuleAddress(c.Alias), c.Database)
		}
	}
	if err := applyStage(ctx, p, neonReleaseStage(neonReleaseAfterProjects, after.Release), stageRunner{}); err != nil {
		return result, err
	}

	remove, err = run.provideForDeploy(ctx, post, os.Stdout)
	result.Cleanup = remove
	if err != nil {
		return result, err
	}

	if opts.NoAWS {
		targets := []string{"module.neon"}
		d, err := neonDesiredFromEnv(env)
		if err != nil {
			return result, err
		}
		if d != nil {
			for alias := range d.connections {
				targets = append(targets, neonAccessModuleAddress(alias))
			}
		}
		for _, c := range post.Retired {
			targets = append(targets, neonAccessModuleAddress(c.Alias))
		}
		result.Step2Targets = neonSortedUnique(targets)
	}

	if entries, err := loadNeonKept(root, envName); err == nil {
		result.Kept = neonKeptReport(entries)
	}
	return result, nil
}

// neonDeletedOutsideError is a deploy that would have to create an object again
// that somebody deleted, with nobody there to agree to it.
type neonDeletedOutsideError struct {
	Objects []string
	EnvName string
}

func (e *neonDeletedOutsideError) Error() string {
	return fmt.Sprintf("neon: %s was created by meroku but deleted outside it [V-N29]; run the deploy interactively to create it again (empty), or remove it from %s.yaml",
		strings.Join(e.Objects, ", "), e.EnvName)
}

// neonPrintStep1Stop says what had already been released when step 1 did not
// go through.
func neonPrintStep1Stop(releases []string, kept []NeonKeptEntry) {
	if len(releases) == 0 {
		return
	}
	fmt.Println("Released from state before step 1:")
	for _, a := range releases {
		fmt.Printf("   %s\n", a)
	}
	for _, l := range neonKeptReport(kept) {
		fmt.Println(l)
	}
}

// runNeonStep1 plans the step-1 targets into their own plan file, shows the
// plan when it has changes, and applies that file. The plan file is removed
// on every return: in create mode it holds the project's owner password.
func runNeonStep1(ctx context.Context, target handoffTarget, opts planStepOptions) (neonStep1Outcome, error) {
	planPath := filepath.Join(opts.Dir, opts.planFile())
	defer os.Remove(planPath)

	if err := runTerraformPlanWithOptions(target, opts); err != nil {
		return neonStep1Outcome{}, err
	}
	cmd, err := newTerraformCmd(ctx, tfState, opts.Dir, "show", "-json", opts.planFile())
	if err != nil {
		return neonStep1Outcome{}, err
	}
	out, err := cmd.Output()
	if err != nil {
		return neonStep1Outcome{}, fmt.Errorf("neon: reading the step-1 plan failed: %w", err)
	}
	var plan TerraformPlanVisual
	if err := json.Unmarshal(out, &plan); err != nil {
		return neonStep1Outcome{}, errors.New("neon: the step-1 plan is not the JSON meroku expects")
	}
	if !planHasChanges(plan) {
		fmt.Println("✅ Neon step 1: the project and databases need no changes.")
		return neonStep1Outcome{NoChanges: true}, nil
	}
	res, err := showModernTerraformPlanTUIWithOptions(string(out), target, planTUIOptions{
		PlanFile:     opts.planFile(),
		Targets:      opts.Targets,
		AllowReplace: false,
		Title:        opts.Title,
	})
	if err != nil {
		return neonStep1Outcome{}, err
	}
	if res.Failed {
		return neonStep1Outcome{}, errors.New("neon: step 1 (project and databases) failed to apply")
	}
	return neonStep1Outcome{Applied: res.Applied}, nil
}

// planHasChanges reports whether a plan does anything.
func planHasChanges(plan TerraformPlanVisual) bool {
	for _, rc := range plan.ResourceChanges {
		for _, a := range rc.Change.Actions {
			if a != "no-op" && a != "read" {
				return true
			}
		}
	}
	return false
}

// ---------------------------------------------------------------------------
// Destroy
// ---------------------------------------------------------------------------

// neonDestroyPrep gets a Neon env's state ready for `terraform destroy`. It
// works from state and the main.tf on disk, reads no YAML, prompts for
// nothing and can run again after a restart.
//
// With a Neon login: V-N39 (nothing is released when it fails); credentials
// for every connection whose database still exists, as the admin role that
// created its roles; roles of a connection whose database is gone recorded
// as kept and the module released. Without one (degraded): every role is
// recorded as kept and every Neon address released. Then every created
// object is recorded as kept, and module.neon and every schema are released
// in one state rm: schemas are never dropped, and nothing under module.neon
// may be destroyed. Last, the deploy-time files for connections main.tf does
// not have, the lock check and the credentials. cleanup deletes the files;
// call it after the destroy.
func neonDestroyPrep(ctx context.Context, out io.Writer, target handoffTarget, tf terraformRunner, api neonAPI, sess *neonSession) (kept []string, cleanup func(), err error) {
	envName := neonEnvName(target)
	root := target.ProjectRoot
	envDir := neonEnvDir(target)
	cleanup = func() { _ = removeNeonDeployFiles(envDir) }
	if sess == nil {
		return nil, cleanup, errNeonSessionRequired
	}
	if !neonSessionDegraded(sess) && api == nil {
		return nil, cleanup, errors.New("neon: the destroy needs a Neon login")
	}

	if err := removeNeonDeployFiles(envDir); err != nil {
		return nil, cleanup, fmt.Errorf("neon: removing old deploy-time files: %w", err)
	}
	run := neonRun{Root: root, EnvName: envName, Dir: envDir, Env: target.Env, API: api, TF: tf, Sess: sess, StateEnv: target.Env}
	p := &preparedEnv{Root: root, Name: envName, Dir: envDir, Env: target.Env, out: out, neon: &run}
	due, err := run.due(ctx, neonReleaseForDestroy)
	if err != nil {
		return nil, cleanup, err
	}
	run.pruneKept(ctx, due.State, nil)
	if err := applyStage(ctx, p, neonReleaseStage(neonReleaseForDestroy, due.Release), stageRunner{}); err != nil {
		return nil, cleanup, err
	}
	if cleanup, err = run.provideForDestroy(ctx, due.Post, out); err != nil {
		return nil, cleanup, err
	}

	entries, err := loadNeonKept(root, envName)
	if err != nil {
		return nil, cleanup, err
	}
	return neonKeptReport(entries), cleanup, nil
}

// mainTFHasNeonModule reports whether envDir's main.tf declares module
// "neon". Its data sources need a configured Neon provider, so a destroy
// without a Neon login is only possible when it does not.
func mainTFHasNeonModule(envDir string) bool {
	data, err := os.ReadFile(filepath.Join(envDir, "main.tf"))
	if err != nil {
		return false
	}
	return neonMainTFModules(data)["neon"]
}

// beginNeonDestroySession starts the session of a destroy of target before
// the destroy screen. Without a usable login it offers: log in, destroy
// without Neon (only when main.tf has no module "neon"), or cancel. It
// returns a no-op clear and a nil session when the env has no Neon.
func beginNeonDestroySession(ctx context.Context, target handoffTarget) (*neonSession, func(), error) {
	envDir := neonEnvDir(target)
	if !isNeonRun(target.Env, envDir) {
		return nil, func() {}, nil
	}
	env := target.Env
	if env.Env == "" {
		env.Env = neonEnvName(target)
	}
	tok, err := ensureNeonSession(ctx, env, false)
	if err == nil {
		sess, clear := beginNeonSession(tok, neonTokenRefresher(defaultNeonAuthDeps()))
		return sess, clear, nil
	}
	var authErr *NeonAuthError
	if !errors.As(err, &authErr) || !interactiveTerminal() {
		return nil, func() {}, err
	}
	if authErr.Kind == neonAuthShort {
		return beginNeonRunSession(ctx, env, true)
	}

	degradedOK := !mainTFHasNeonModule(envDir)
	fmt.Printf("⚠️  %s.\n", authErr.Error())
	var options []string
	var actions []string
	if authErr.Kind != neonAuthNeonctlMissing {
		options = append(options, "Log in (opens a browser)")
		actions = append(actions, "login")
	}
	if degradedOK {
		options = append(options, "Destroy without Neon: forget the Neon roles in state — they stay in Neon, listed")
		actions = append(actions, "degraded")
	} else {
		fmt.Printf("   To destroy without a Neon login, remove `neon:` from %s.yaml, run `meroku generate %s`, then destroy again.\n", env.Env, env.Env)
	}
	options = append(options, "Cancel")
	actions = append(actions, "cancel")

	choice := neonAuthPrompt("How do you want to continue?", options)
	if choice < 0 || choice >= len(actions) {
		return nil, func() {}, err
	}
	switch actions[choice] {
	case "login":
		if lerr := neonLogin(ctx); lerr != nil {
			return nil, func() {}, &NeonAuthError{Kind: authErr.Kind, Err: lerr}
		}
		return beginNeonRunSession(ctx, env, true)
	case "degraded":
		sess, clear := beginDegradedNeonSession()
		return sess, clear, nil
	}
	return nil, func() {}, err
}

// ---------------------------------------------------------------------------
// Reconnect plan and import
// ---------------------------------------------------------------------------

// ensureNeonTerraformSession makes a terraform command outside a deploy or
// destroy (the reconnect plan, an import) possible in a Neon env: Neon login,
// session, credentials and deploy-time files, without step 1. When step 1
// would create something, it stops: deploy this env first. With a session
// already active (an import inside a deploy) it does nothing. cleanup clears
// what it set up.
func ensureNeonTerraformSession(ctx context.Context, target handoffTarget) (cleanup func(), err error) {
	noop := func() {}
	if currentNeonSession() != nil {
		return noop, nil
	}
	envDir := neonEnvDir(target)
	if !isNeonRun(target.Env, envDir) && !isNeonDir(envDir) {
		return noop, nil
	}
	env := target.Env
	if env.Env == "" {
		env.Env = neonEnvName(target)
	}
	sess, clear, err := beginNeonRunSession(ctx, env, interactiveTerminal())
	if err != nil {
		return noop, err
	}
	fail := func(err error) (func(), error) {
		_ = removeNeonDeployFiles(envDir)
		clear()
		return noop, err
	}

	st, err := readNeonState(ctx, terraformOutputRunner, envDir)
	if err != nil {
		return fail(err)
	}
	for _, addr := range expectedNeonAddresses(env.Neon) {
		if !st.Managed[addr] {
			return fail(fmt.Errorf("neon: %s is not created yet; deploy this env first", addr))
		}
	}
	api := newNeonAPI(neonSessionToken(sess))
	post, err := resolveNeon(ctx, api, nil, env, st, neonPhasePost)
	if err != nil {
		return fail(err)
	}
	if len(post.Problems) > 0 {
		return fail(neonProblemsError(post.Problems))
	}
	if len(post.Dropped) > 0 {
		return fail(errors.New("neon: a Neon connection in state lost its database; deploy this env first"))
	}
	creds, err := neonCredentialsJSON(post.Credentials)
	if err != nil {
		return fail(err)
	}
	sess.SetCredentials(creds)
	mainTF, err := os.ReadFile(filepath.Join(envDir, "main.tf"))
	if err != nil {
		return fail(fmt.Errorf("neon: reading main.tf: %w", err))
	}
	remove, err := writeNeonRetiredFiles(envDir, post.Retired, post.SSMExclude, mainTF)
	if err != nil {
		remove()
		return fail(err)
	}
	return func() {
		remove()
		clear()
	}, nil
}

// neonTargetForDir is the target of a terraform dir env/<env> under a
// project root, with the env YAML read but never migrated or written.
func neonTargetForDir(dir string) handoffTarget {
	abs, err := filepath.Abs(dir)
	if err != nil {
		abs = dir
	}
	envName := filepath.Base(abs)
	root := filepath.Dir(filepath.Dir(abs))
	t := handoffTarget{ProjectRoot: root, EnvName: envName}
	if t.Env, err = loadEnvOfRoot(root, envName); err != nil {
		t.EnvLoadError = err.Error()
	}
	return t
}
