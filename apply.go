package main

// Non-interactive mode. The team-prs dashboard does the choosing in a browser
// and hands the result to `deploy-builder apply` as a JSON spec on stdin, so the
// git work (worktree, index recovery, sync and merge order) stays in one place.
//
// Human-readable progress still goes to stdout. With --events-fd the same
// progress is also written as JSON lines to that descriptor, which is what lets
// the dashboard show per-branch status without scraping the text.

import (
	"encoding/json"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"
)

type applyBranch struct {
	Name   string `json:"name"`
	Author string `json:"author"`
}

type applySpec struct {
	// Action is "create" (new deploy branch from origin/master), "add" (merge
	// more branches into an existing deploy) or "resync" (re-merge the branches
	// a deploy already has; Branches narrows it to a subset).
	Action       string        `json:"action"`
	DeployBranch string        `json:"deploy_branch"`
	Branches     []applyBranch `json:"branches"`
}

var eventsOut *os.File

func openEvents(fd string) {
	n, err := strconv.Atoi(fd)
	if err != nil || n < 3 {
		return
	}
	// Keep the descriptor out of the git and ssh processes we spawn: one that
	// lingers (an ssh ControlMaster, say) would hold the reader's pipe open
	// long after we exit.
	syscall.CloseOnExec(n)
	eventsOut = os.NewFile(uintptr(n), "events")
}

func emit(kind string, fields map[string]interface{}) {
	if eventsOut == nil {
		return
	}
	ev := map[string]interface{}{"type": kind}
	for k, v := range fields {
		ev[k] = v
	}
	if data, err := json.Marshal(ev); err == nil {
		eventsOut.Write(append(data, '\n'))
	}
}

// emitStep reports one step of syncAndMergeBranch. step is one of checkout,
// pull, sync, push, merge; status is start, ok, changed, warn or fail.
func emitStep(branch, step, status string) {
	emit("step", map[string]interface{}{"branch": branch, "step": step, "status": status})
}

// emitConflict reports a merge that stopped on conflicts. stage is "sync"
// (origin/master into the feature branch) or "merge" (feature into deploy).
func emitConflict(branch, stage string) {
	if eventsOut == nil {
		return
	}
	out, _ := runCommandSilent("git", "diff", "--name-only", "--diff-filter=U")
	files := []string{}
	for _, f := range strings.Split(strings.TrimSpace(out), "\n") {
		if f != "" {
			files = append(files, f)
		}
	}
	emit("conflict", map[string]interface{}{"branch": branch, "stage": stage, "files": files})
}

// applyFail prints the reason, reports it as an event, and returns false so
// callers can `return applyFail(...)`.
func applyFail(format string, args ...interface{}) bool {
	msg := fmt.Sprintf(format, args...)
	fmt.Printf("\n%s%s%s\n", Red, msg, Reset)
	emit("error", map[string]interface{}{"message": msg})
	return false
}

func validBranchName(name string) bool {
	if name == "" || strings.HasPrefix(name, "-") {
		return false
	}
	_, err := runCommandSilent("git", "check-ref-format", "--branch", name)
	return err == nil
}

// isKnownDeploy reports whether deploy-builder has built a deploy branch of
// this name, which is what its metadata file records.
func isKnownDeploy(name string) bool {
	meta, err := loadDeployMetadata(name)
	return err == nil && meta.DeployBranch != ""
}

func readApplySpec(r io.Reader) (applySpec, error) {
	var spec applySpec
	if err := json.NewDecoder(r).Decode(&spec); err != nil {
		return spec, fmt.Errorf("could not read spec from stdin: %v", err)
	}

	switch spec.Action {
	case "create", "add", "resync":
	default:
		return spec, fmt.Errorf("unknown action %q (want create, add or resync)", spec.Action)
	}

	if !isDeployBranch(spec.DeployBranch) || !validBranchName(spec.DeployBranch) ||
		strings.HasSuffix(spec.DeployBranch, "-") {
		return spec, fmt.Errorf("'%s' is not a deploy branch name (want YYYYMMDD-summary)", spec.DeployBranch)
	}

	seen := make(map[string]bool)
	var branches []applyBranch
	for _, b := range spec.Branches {
		b.Name = strings.TrimPrefix(strings.TrimSpace(b.Name), "origin/")
		if b.Name == "master" || b.Name == "main" || !validBranchName(b.Name) {
			return spec, fmt.Errorf("'%s' cannot be merged into a deploy branch", b.Name)
		}
		// A date-led name alone proves nothing: feature branches are named that
		// way too. Only a branch this tool built as a deploy is refused.
		if b.Name == spec.DeployBranch || isKnownDeploy(b.Name) {
			return spec, fmt.Errorf("'%s' is itself a deploy branch, so it cannot be merged into one", b.Name)
		}
		if seen[b.Name] {
			continue
		}
		seen[b.Name] = true
		if b.Author == "" {
			b.Author = "Other"
		}
		branches = append(branches, b)
	}
	spec.Branches = branches

	if spec.Action != "resync" && len(spec.Branches) == 0 {
		return spec, fmt.Errorf("no branches given")
	}
	return spec, nil
}

// applyMain is the entry point for `deploy-builder apply`. It never prompts.
func applyMain() bool {
	nonInteractive = true

	if !configExists() {
		return applyFail("No configuration found. Run 'deploy-builder --setup' first.")
	}
	if err := loadConfig(); err != nil {
		return applyFail("Error loading config: %v", err)
	}
	if _, err := runCommandSilent("git", "rev-parse", "--show-toplevel"); err != nil {
		return applyFail("Not in a git repository")
	}

	spec, err := readApplySpec(os.Stdin)
	if err != nil {
		return applyFail("%v", err)
	}

	setupWorktree()
	startBackgroundFetch()

	names := make([]string, len(spec.Branches))
	for i, b := range spec.Branches {
		names[i] = b.Name
	}
	emit("start", map[string]interface{}{
		"action":        spec.Action,
		"deploy_branch": spec.DeployBranch,
		"branches":      names,
		"worktree":      worktreePath,
	})

	switch spec.Action {
	case "create":
		return applyCreate(spec)
	case "add":
		return applyAdd(spec)
	default:
		return applyResync(spec)
	}
}

func applyCreate(spec applySpec) bool {
	deploy := spec.DeployBranch

	if err := awaitBackgroundFetch("Fetching latest from origin..."); err != nil {
		return applyFail("Could not fetch from origin: %v", err)
	}
	if gitRefExists("refs/heads/"+deploy) || gitRefExists("refs/remotes/origin/"+deploy) {
		return applyFail("Deploy branch '%s' already exists. Add to it or resync it instead.", deploy)
	}

	fmt.Printf("%sCreating %s from origin/master...%s", Bold, deploy, Reset)
	if _, err := runCommandQuiet("git", "checkout", "-b", deploy, "origin/master"); err != nil {
		fmt.Printf(" %s✗%s\n", Red, Reset)
		return applyFail("Could not create deploy branch '%s'", deploy)
	}
	fmt.Printf(" %s✓%s\n", Green, Reset)

	// Save metadata now so branches are remembered if a merge fails
	var names []string
	authors := make(map[string]string)
	for _, b := range spec.Branches {
		names = append(names, b.Name)
		authors[b.Name] = b.Author
	}
	saveDeployMetadata(deploy, names, authors)

	if !applyMergeAll(deploy, names, func(int) bool { return false }, nil) {
		return false
	}
	return applyFinish(deploy)
}

func applyAdd(spec applySpec) bool {
	deploy := spec.DeployBranch

	if !checkoutDeployBranch(deploy) {
		return applyFail("Could not check out deploy branch '%s'", deploy)
	}
	if err := awaitBackgroundFetch("Fetching latest from origin..."); err != nil {
		return applyFail("Could not fetch from origin: %v", err)
	}

	var names []string
	authors := make(map[string]string)
	for _, b := range spec.Branches {
		names = append(names, b.Name)
		authors[b.Name] = b.Author
	}

	// Record each branch as it lands, so a later failure does not forget the
	// ones that are already in the deploy branch.
	record := func(branch string) {
		addBranchesToDeployMetadata(deploy, []string{branch}, map[string]string{branch: authors[branch]})
	}
	if !applyMergeAll(deploy, names, func(int) bool { return true }, record) {
		return false
	}
	return applyFinish(deploy)
}

func applyResync(spec applySpec) bool {
	deploy := spec.DeployBranch

	meta, err := loadDeployMetadata(deploy)
	if err != nil || len(meta.Branches) == 0 {
		return applyFail("No previously merged branches found for deploy branch '%s'.", deploy)
	}

	names := meta.Branches
	if len(spec.Branches) > 0 {
		known := make(map[string]bool)
		for _, b := range meta.Branches {
			known[b] = true
		}
		names = nil
		for _, b := range spec.Branches {
			if !known[b.Name] {
				return applyFail("'%s' is not part of deploy branch '%s'. Add it instead.", b.Name, deploy)
			}
			names = append(names, b.Name)
		}
	}

	if !checkoutDeployBranch(deploy) {
		return applyFail("Could not check out deploy branch '%s'", deploy)
	}
	if err := awaitBackgroundFetch("Fetching latest from origin..."); err != nil {
		return applyFail("Could not fetch from origin: %v", err)
	}

	// Only the first branch is synced with master: merging it brings master's
	// latest into the deploy branch without merging master there directly.
	if !applyMergeAll(deploy, names, func(i int) bool { return i == 0 }, nil) {
		return false
	}
	return applyFinish(deploy)
}

// applyMergeAll runs syncAndMergeBranch for each branch in order, stopping at
// the first failure. onMerged, if set, is called after each branch lands.
func applyMergeAll(deploy string, names []string, syncWithMaster func(i int) bool, onMerged func(branch string)) bool {
	for i, name := range names {
		fmt.Printf("\n%s[%d/%d]%s ", Cyan, i+1, len(names), Reset)
		emit("branch", map[string]interface{}{"branch": name, "status": "start", "index": i, "total": len(names)})

		if err := syncAndMergeBranch(name, deploy, syncWithMaster(i)); err != nil {
			fmt.Printf("\n%s%v%s\n", Red, err, Reset)
			status := "fail"
			if err == errMergeConflict {
				status = "conflict"
			}
			emit("branch", map[string]interface{}{"branch": name, "status": status, "message": err.Error()})
			emit("error", map[string]interface{}{"message": fmt.Sprintf("%s: %v", name, err)})
			return false
		}

		if onMerged != nil {
			onMerged(name)
		}
		emit("branch", map[string]interface{}{"branch": name, "status": "ok"})
	}
	return true
}

// applyFinish prints the summary of everything the deploy branch now holds and
// pushes it. Putting it on a preview server is left to the caller.
func applyFinish(deploy string) bool {
	authors := make(map[string][]string)
	if meta, err := loadDeployMetadata(deploy); err == nil {
		authors = lookupAuthorsForBranches(meta.Branches, nil, meta)
	}
	showCompletionSummary(deploy, authors)

	emit("push", map[string]interface{}{"status": "start"})
	if !pushDeployBranch(deploy) {
		emit("push", map[string]interface{}{"status": "fail"})
		return applyFail("Could not push '%s' to origin", deploy)
	}
	emit("push", map[string]interface{}{"status": "ok"})

	fmt.Printf("\n%s%sDone!%s\n\n", Bold, Green, Reset)
	emit("done", map[string]interface{}{"deploy_branch": deploy, "authors": authors})
	return true
}

// listDeploys prints every known deploy branch as JSON, newest first.
func listDeploys() {
	deploys := []DeployMetadata{}

	entries, _ := os.ReadDir(getDeploysDir())
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}
		meta, err := loadDeployMetadata(strings.TrimSuffix(entry.Name(), ".json"))
		if err != nil || meta.DeployBranch == "" {
			continue
		}
		deploys = append(deploys, *meta)
	}

	updated := func(m DeployMetadata) time.Time {
		t, _ := time.Parse(time.RFC3339, m.UpdatedAt)
		return t
	}
	sort.SliceStable(deploys, func(i, j int) bool {
		return updated(deploys[i]).After(updated(deploys[j]))
	})

	out := map[string]interface{}{"deploys": deploys}
	if loadConfig() == nil {
		out["worktree"] = getWorktreePath(config.RepoSlug)
	}

	data, _ := json.MarshalIndent(out, "", "  ")
	fmt.Println(string(data))
}
