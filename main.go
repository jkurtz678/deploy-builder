package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/chzyer/readline"
)

// ANSI color codes
const (
	Reset   = "\033[0m"
	Bold    = "\033[1m"
	Cyan    = "\033[36m"
	Yellow  = "\033[33m"
	Green   = "\033[32m"
	Red     = "\033[31m"
	Magenta = "\033[35m"
	Dim     = "\033[2m"
)

// Config represents the user's configuration
type Config struct {
	Workspace      string          `json:"workspace"`
	RepoSlug       string          `json:"repo_slug"`
	Username       string          `json:"username"`
	Team           []TeamMember    `json:"team"`
	SSHUsername    string          `json:"ssh_username,omitempty"`
	JumpServer     string          `json:"jump_server,omitempty"`
	SSHKeyName     string          `json:"ssh_key_name,omitempty"`
	PreviewServers []PreviewServer `json:"preview_servers,omitempty"`
}

type PreviewServer struct {
	Name     string `json:"name"`
	EnvName  string `json:"env_name,omitempty"`
	Hostname string `json:"hostname,omitempty"`
	Command  string `json:"command,omitempty"` // Optional: custom command override; use {branch} as placeholder
}

type Author struct {
	DisplayName string `json:"display_name"`
	Nickname    string `json:"nickname"`
}

type Branch struct {
	Name string `json:"name"`
}

type Source struct {
	Branch Branch `json:"branch"`
}

type User struct {
	DisplayName string `json:"display_name"`
	Nickname    string `json:"nickname"`
}

type Participant struct {
	Approved bool   `json:"approved"`
	User     User   `json:"user"`
	Role     string `json:"role"`
}

type PullRequest struct {
	ID           int           `json:"id"`
	Title        string        `json:"title"`
	Author       Author        `json:"author"`
	Source       Source        `json:"source"`
	Participants []Participant `json:"participants"`
}

type PullRequestsResponse struct {
	Values []PullRequest `json:"values"`
}

type TeamMember struct {
	Name      string `json:"name"`
	QueryType string `json:"query_type"` // "uuid" or "nickname"
	Query     string `json:"query"`
}

type BranchInfo struct {
	Name    string
	Author  string
	PRTitle string
	PRID    int
}

var config Config
var useWorktree, cleanWorktree bool

// nonInteractive is set by `apply`: stdin carries the spec, so nothing may prompt.
var nonInteractive bool
var worktreePath, mainRepoPath string

func getConfigDir() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".config", "deploy-builder")
}

func getConfigPath() string {
	return filepath.Join(getConfigDir(), "config.json")
}

func getEnvPath() string {
	return filepath.Join(getConfigDir(), ".env")
}

func getDeploysDir() string {
	return filepath.Join(getConfigDir(), "deploys")
}

func getWorktreeDir() string {
	return filepath.Join(getConfigDir(), "worktrees")
}

func getWorktreePath(repoSlug string) string {
	return filepath.Join(getWorktreeDir(), repoSlug)
}

func setupWorktree() {
	var err error
	mainRepoPath, err = os.Getwd()
	if err != nil {
		fmt.Printf("%sError: Could not determine current directory: %v%s\n", Red, err, Reset)
		os.Exit(1)
	}

	wtPath := getWorktreePath(config.RepoSlug)
	worktreePath = wtPath

	if cleanWorktree {
		fmt.Printf("Cleaning worktree...")
		runCommandSilent("git", "worktree", "remove", "--force", wtPath)
		os.RemoveAll(wtPath)
		runCommandSilent("git", "worktree", "prune")
		fmt.Printf(" %s✓%s\n", Green, Reset)
	}

	// Check if worktree directory already exists
	if _, statErr := os.Stat(filepath.Join(wtPath, ".git")); statErr == nil {
		// Worktree exists, reuse it
		fmt.Printf("%sUsing worktree: %s%s\n", Dim, wtPath, Reset)
		if err := os.Chdir(wtPath); err != nil {
			fmt.Printf("%sError: Could not enter worktree: %v%s\n", Red, err, Reset)
			os.Exit(1)
		}

		// Abort any in-progress operations from a previous run
		runGitSilent("merge", "--abort")
		runGitSilent("rebase", "--abort")

		// Reset to origin/master for a clean starting state
		runGitQuiet("fetch", "origin")
		runGitQuiet("checkout", "-f", "--detach", "origin/master")
		runGitQuiet("clean", "-fd")
	} else {
		// Create new worktree
		fmt.Printf("Creating worktree at %s...", wtPath)
		if err := os.MkdirAll(filepath.Dir(wtPath), 0755); err != nil {
			fmt.Printf(" %s✗%s\n", Red, Reset)
			fmt.Printf("%sError creating worktree directory: %v%s\n", Red, err, Reset)
			os.Exit(1)
		}

		if _, err := runCommandQuiet("git", "worktree", "add", "--detach", wtPath, "origin/master"); err != nil {
			fmt.Printf(" %s✗%s\n", Red, Reset)
			os.Exit(1)
		}
		fmt.Printf(" %s✓%s\n", Green, Reset)

		if err := os.Chdir(wtPath); err != nil {
			fmt.Printf("%sError: Could not enter worktree: %v%s\n", Red, err, Reset)
			os.Exit(1)
		}
	}
}

func getDeployMetadataPath(branchName string) string {
	// Sanitize branch name for filename
	safeName := strings.ReplaceAll(branchName, "/", "_")
	return filepath.Join(getDeploysDir(), safeName+".json")
}

// DeployMetadata tracks which branches were merged into a deploy branch
type DeployMetadata struct {
	DeployBranch  string            `json:"deploy_branch"`
	Branches      []string          `json:"branches"`
	BranchAuthors map[string]string `json:"branch_authors,omitempty"`
	UpdatedAt     string            `json:"updated_at"`
}

func loadDeployMetadata(deployBranch string) (*DeployMetadata, error) {
	path := getDeployMetadataPath(deployBranch)
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}

	var meta DeployMetadata
	if err := json.Unmarshal(data, &meta); err != nil {
		return nil, err
	}
	return &meta, nil
}

func saveDeployMetadata(deployBranch string, branches []string, branchAuthors map[string]string) error {
	dir := getDeploysDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	meta := DeployMetadata{
		DeployBranch:  deployBranch,
		Branches:      branches,
		BranchAuthors: branchAuthors,
		UpdatedAt:     time.Now().Format(time.RFC3339),
	}

	data, err := json.MarshalIndent(meta, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(getDeployMetadataPath(deployBranch), data, 0644)
}

func addBranchesToDeployMetadata(deployBranch string, newBranches []string, newAuthors map[string]string) error {
	meta, err := loadDeployMetadata(deployBranch)
	if err != nil {
		// No existing metadata, create new
		return saveDeployMetadata(deployBranch, newBranches, newAuthors)
	}

	// Add new branches, avoiding duplicates
	existing := make(map[string]bool)
	for _, b := range meta.Branches {
		existing[b] = true
	}
	for _, b := range newBranches {
		if !existing[b] {
			meta.Branches = append(meta.Branches, b)
		}
	}

	// Merge author maps
	if meta.BranchAuthors == nil {
		meta.BranchAuthors = make(map[string]string)
	}
	for branch, author := range newAuthors {
		meta.BranchAuthors[branch] = author
	}

	return saveDeployMetadata(deployBranch, meta.Branches, meta.BranchAuthors)
}

// findMostRecentDeploy reads all deploy metadata files and returns the most recently updated one.
func findMostRecentDeploy() *DeployMetadata {
	dir := getDeploysDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}

	var best *DeployMetadata
	var bestTime time.Time

	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".json") {
			continue
		}

		data, err := os.ReadFile(filepath.Join(dir, entry.Name()))
		if err != nil {
			continue
		}

		var meta DeployMetadata
		if err := json.Unmarshal(data, &meta); err != nil {
			continue
		}

		t, err := time.Parse(time.RFC3339, meta.UpdatedAt)
		if err != nil {
			continue
		}

		if best == nil || t.After(bestTime) {
			bestTime = t
			m := meta // copy
			best = &m
		}
	}

	return best
}

// selectCreateOrResync presents the user with a choice to continue the most recent deploy or create a new one.
func selectCreateOrResync(recentDeploy *DeployMetadata) string {
	branchCount := len(recentDeploy.Branches)
	continueLabel := fmt.Sprintf("[~] Continue deploy: %s (%d branches)", recentDeploy.DeployBranch, branchCount)
	createLabel := "[+] Create new deploy branch"
	options := continueLabel + "\n" + createLabel

	cmd := exec.Command("fzf",
		"--header=What would you like to do?",
		"--prompt=> ",
		"--height=~10",
		"--border=rounded",
		"--ansi",
		"--no-info")
	cmd.Stdin = strings.NewReader(options)
	cmd.Stderr = os.Stderr

	output, err := cmd.Output()
	if err != nil {
		return "create"
	}

	if strings.Contains(string(output), "Continue deploy") {
		return "resync"
	}
	return "create"
}

func loadEnvFile() {
	data, err := os.ReadFile(getEnvPath())
	if err != nil {
		return // .env file doesn't exist, that's ok
	}

	lines := strings.Split(string(data), "\n")
	for _, line := range lines {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.SplitN(line, "=", 2)
		if len(parts) == 2 {
			key := strings.TrimSpace(parts[0])
			value := strings.TrimSpace(parts[1])
			// Remove quotes if present
			value = strings.Trim(value, "\"'")
			if os.Getenv(key) == "" {
				os.Setenv(key, value)
			}
		}
	}
}

func saveEnvFile(password string) error {
	dir := getConfigDir()
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	content := fmt.Sprintf("BITBUCKET_API_KEY=%s\n", password)
	return os.WriteFile(getEnvPath(), []byte(content), 0600) // 0600 for security
}

func loadConfig() error {
	configPath := getConfigPath()
	data, err := os.ReadFile(configPath)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, &config)
}

func saveConfig() error {
	configPath := getConfigPath()

	// Create directory if it doesn't exist
	dir := filepath.Dir(configPath)
	if err := os.MkdirAll(dir, 0755); err != nil {
		return err
	}

	data, err := json.MarshalIndent(config, "", "  ")
	if err != nil {
		return err
	}

	return os.WriteFile(configPath, data, 0644)
}

func configExists() bool {
	_, err := os.Stat(getConfigPath())
	return err == nil
}

// PRAuthor represents a unique PR author for selection
type PRAuthor struct {
	DisplayName string
	Nickname    string
	UUID        string
}

func fetchRecentPRAuthors(workspace, repo, username string) ([]PRAuthor, error) {
	baseURL := fmt.Sprintf("https://api.bitbucket.org/2.0/repositories/%s/%s/pullrequests", workspace, repo)

	params := url.Values{}
	params.Add("pagelen", "50")
	params.Add("fields", "values.author")

	fullURL := fmt.Sprintf("%s?%s", baseURL, params.Encode())

	req, err := http.NewRequest("GET", fullURL, nil)
	if err != nil {
		return nil, err
	}

	bbPassword := os.Getenv("BITBUCKET_API_KEY")
	if bbPassword == "" {
		return nil, fmt.Errorf("BITBUCKET_API_KEY not set")
	}
	req.SetBasicAuth(username, bbPassword)
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("API returned status %d", resp.StatusCode)
	}

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	var response struct {
		Values []struct {
			Author struct {
				DisplayName string `json:"display_name"`
				Nickname    string `json:"nickname"`
				UUID        string `json:"uuid"`
			} `json:"author"`
		} `json:"values"`
	}

	if err := json.Unmarshal(body, &response); err != nil {
		return nil, err
	}

	// Deduplicate authors
	seen := make(map[string]bool)
	var authors []PRAuthor
	for _, pr := range response.Values {
		if !seen[pr.Author.UUID] {
			seen[pr.Author.UUID] = true
			authors = append(authors, PRAuthor{
				DisplayName: pr.Author.DisplayName,
				Nickname:    pr.Author.Nickname,
				UUID:        pr.Author.UUID,
			})
		}
	}

	return authors, nil
}

func selectTeamMembersWithFzf(authors []PRAuthor) []TeamMember {
	var fzfInput strings.Builder
	authorMap := make(map[string]PRAuthor)

	for _, a := range authors {
		line := fmt.Sprintf("%-30s │ %s", a.DisplayName, a.Nickname)
		fzfInput.WriteString(line + "\n")
		authorMap[a.DisplayName] = a
	}

	header := fmt.Sprintf("%-30s │ %s", "Name", "Nickname")
	divider := strings.Repeat("─", 50)

	cmd := exec.Command("fzf", "--multi",
		"--header="+header+"\n"+divider+"\nTAB=select  ENTER=confirm",
		"--bind=tab:toggle,shift-tab:toggle",
		"--prompt=> ",
		"--height=50%",
		"--border=rounded",
		"--ansi",
		"--pointer=>",
		"--marker=*")
	cmd.Stdin = strings.NewReader(fzfInput.String())
	cmd.Stderr = os.Stderr

	output, err := cmd.Output()
	if err != nil {
		return nil
	}

	var selected []TeamMember
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		// Extract display name (first column before │)
		parts := strings.Split(line, "│")
		if len(parts) > 0 {
			displayName := strings.TrimSpace(parts[0])
			if author, ok := authorMap[displayName]; ok {
				// Use UUID for more reliable matching
				selected = append(selected, TeamMember{
					Name:      author.DisplayName,
					QueryType: "uuid",
					Query:     author.UUID,
				})
			}
		}
	}

	return selected
}

func runSetup() {
	fmt.Printf("\n%s%s Deploy Builder Setup %s\n", Bold, Cyan, Reset)
	fmt.Printf("%s%s%s\n\n", Dim, strings.Repeat("─", 50), Reset)

	if configExists() {
		fmt.Printf("%sExisting configuration found.%s\n", Yellow, Reset)
		if !promptYesNo("Overwrite existing config?") {
			fmt.Println("Setup cancelled.")
			return
		}
		fmt.Println()
	}

	// Bitbucket settings
	fmt.Printf("%sBitbucket Settings%s\n", Bold, Reset)
	fmt.Printf("%s(Find these in your repo URL: bitbucket.org/{workspace}/{repo})%s\n\n", Dim, Reset)

	config.Workspace = prompt("Workspace: ")
	config.RepoSlug = prompt("Repository slug: ")
	config.Username = prompt("Your Atlassian account email: ")

	// Check for API token
	if os.Getenv("BITBUCKET_API_KEY") == "" {
		fmt.Printf("\n%sBitbucket API Token%s\n", Bold, Reset)
		fmt.Printf("%sApp passwords are deprecated. Create a token at: https://id.atlassian.com/manage-profile/security/api-tokens%s\n", Dim, Reset)
		fmt.Printf("%sScope it for Bitbucket with: Repositories (Read), Pull requests (Read)%s\n\n", Dim, Reset)
		password := prompt("API token: ")
		if password != "" {
			if err := saveEnvFile(password); err != nil {
				fmt.Printf("%sWarning: Could not save password: %v%s\n", Yellow, err, Reset)
			} else {
				os.Setenv("BITBUCKET_API_KEY", password)
				fmt.Printf("%s✓ Password saved to %s%s\n", Green, getEnvPath(), Reset)
			}
		}
	} else {
		fmt.Printf("\n%s✓ Bitbucket API key found%s\n", Green, Reset)
	}

	// Team members - try to fetch from repo
	fmt.Printf("\n%sTeam Members%s\n", Bold, Reset)
	fmt.Printf("Fetching recent PR authors from %s/%s...\n", config.Workspace, config.RepoSlug)

	authors, err := fetchRecentPRAuthors(config.Workspace, config.RepoSlug, config.Username)
	if err != nil {
		fmt.Printf("%sWarning: Could not fetch authors: %v%s\n", Yellow, err, Reset)
		fmt.Println("You can add team members manually by editing the config file.")
		config.Team = []TeamMember{}
	} else if len(authors) == 0 {
		fmt.Printf("%sNo PR authors found in the repository.%s\n", Yellow, Reset)
		config.Team = []TeamMember{}
	} else {
		fmt.Printf("Found %d unique authors. Select your team members:\n\n", len(authors))
		config.Team = selectTeamMembersWithFzf(authors)

		if len(config.Team) == 0 {
			fmt.Printf("%sNo team members selected.%s\n", Yellow, Reset)
		} else {
			fmt.Printf("\n%s✓ Selected %d team members:%s\n", Green, len(config.Team), Reset)
			for _, m := range config.Team {
				fmt.Printf("  • %s\n", m.Name)
			}
		}
	}

	if len(config.Team) == 0 {
		fmt.Printf("\n%sYou can edit the config later at: %s%s\n", Dim, getConfigPath(), Reset)
	}

	// Preview servers (optional)
	fmt.Printf("\n%sPreview Servers (Optional)%s\n", Bold, Reset)
	fmt.Printf("%sDeploy branches to preview environments via SSH.%s\n\n", Dim, Reset)

	config.PreviewServers = []PreviewServer{}
	if promptYesNo("Set up preview servers?") {
		promptPreviewServers()
	}

	// Save config
	if err := saveConfig(); err != nil {
		fmt.Printf("%sError saving config: %v%s\n", Red, err, Reset)
		os.Exit(1)
	}

	fmt.Printf("\n%s✓ Configuration saved to %s%s\n", Green, getConfigPath(), Reset)
}

func getPRsForMember(member TeamMember) ([]PullRequest, error) {
	baseURL := fmt.Sprintf("https://api.bitbucket.org/2.0/repositories/%s/%s/pullrequests",
		config.Workspace, config.RepoSlug)

	params := url.Values{}
	if member.QueryType == "uuid" {
		params.Add("q", fmt.Sprintf(`state="OPEN" AND author.uuid="%s"`, member.Query))
	} else {
		params.Add("q", fmt.Sprintf(`state="OPEN" AND author.nickname="%s"`, member.Query))
	}
	params.Add("pagelen", "50")
	params.Add("fields", "values.id,values.title,values.author,values.source,values.participants")

	fullURL := fmt.Sprintf("%s?%s", baseURL, params.Encode())

	req, err := http.NewRequest("GET", fullURL, nil)
	if err != nil {
		return nil, err
	}

	bbPassword := os.Getenv("BITBUCKET_API_KEY")
	if bbPassword == "" {
		fmt.Printf("%sError: BITBUCKET_API_KEY environment variable not set%s\n", Red, Reset)
		fmt.Println("Add to your shell config:")
		fmt.Println("  export BITBUCKET_API_KEY=\"your-api-key\"")
		os.Exit(1)
	}
	req.SetBasicAuth(config.Username, bbPassword)
	req.Header.Set("Accept", "application/json")

	client := &http.Client{Timeout: 30 * time.Second}
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if resp.StatusCode != 200 {
		return nil, fmt.Errorf("bitbucket API returned status %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}

	var prResponse PullRequestsResponse
	if err := json.Unmarshal(body, &prResponse); err != nil {
		return nil, err
	}

	return prResponse.Values, nil
}

func fetchAllTeamBranches() ([]BranchInfo, map[string][]PullRequest, error) {
	prsByMember := make(map[string][]PullRequest)

	type result struct {
		member TeamMember
		prs    []PullRequest
		err    error
	}

	results := make(chan result, len(config.Team))
	for _, member := range config.Team {
		member := member
		go func() {
			prs, err := getPRsForMember(member)
			results <- result{member: member, prs: prs, err: err}
		}()
	}

	for i := 0; i < len(config.Team); i++ {
		r := <-results
		if r.err != nil {
			fmt.Fprintf(os.Stderr, "%sWarning: Error fetching PRs for %s: %v%s\n", Yellow, r.member.Name, r.err, Reset)
			continue
		}
		prsByMember[r.member.Name] = r.prs
	}

	// Iterate config.Team in original order so the branch list is deterministic.
	var branches []BranchInfo
	for _, member := range config.Team {
		for _, pr := range prsByMember[member.Name] {
			branches = append(branches, BranchInfo{
				Name:    pr.Source.Branch.Name,
				Author:  member.Name,
				PRTitle: pr.Title,
				PRID:    pr.ID,
			})
		}
	}

	return branches, prsByMember, nil
}

func displayPROverview(prsByMember map[string][]PullRequest) {
	fmt.Printf("\n%s%s Open PRs by Team %s\n", Bold, Cyan, Reset)
	fmt.Printf("%s%s%s\n", Dim, strings.Repeat("─", 70), Reset)

	totalPRs := 0
	for _, member := range config.Team {
		prs := prsByMember[member.Name]
		fmt.Printf("\n%s%s%s %s(%d PRs)%s\n", Bold, Yellow, member.Name, Dim, len(prs), Reset)

		if len(prs) == 0 {
			fmt.Printf("  %sNo open pull requests%s\n", Dim, Reset)
			continue
		}

		for _, pr := range prs {
			totalPRs++
			prNum := fmt.Sprintf("#%d", pr.ID)
			title := truncate(pr.Title, 45)

			approvalCount, approvers := getApprovalStatus(pr.Participants)
			var approvalStr string
			if approvalCount > 0 {
				approverNames := strings.Join(approvers, ", ")
				approvalStr = fmt.Sprintf("%s✓ %d (%s)%s", Green, approvalCount, approverNames, Reset)
			} else {
				approvalStr = fmt.Sprintf("%s○ No approvals%s", Red, Reset)
			}

			fmt.Printf("  %s%-6s%s %s\n", Green, prNum, Reset, title)
			fmt.Printf("         %s%s%s  %s\n", Dim, truncate(pr.Source.Branch.Name, 50), Reset, approvalStr)
		}
	}

	fmt.Printf("\n%s%s%s\n", Dim, strings.Repeat("─", 70), Reset)
	fmt.Printf("%sTotal: %d open PRs%s\n\n", Bold, totalPRs, Reset)
}

func getApprovalStatus(participants []Participant) (int, []string) {
	approvalCount := 0
	var approvers []string
	for _, p := range participants {
		if p.Approved {
			approvalCount++
			approvers = append(approvers, p.User.DisplayName)
		}
	}
	return approvalCount, approvers
}

func runCommand(name string, args ...string) error {
	cmd := exec.Command(name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	cmd.Stdin = os.Stdin
	return cmd.Run()
}

func runCommandSilent(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	output, err := cmd.CombinedOutput()
	return string(output), err
}

// runCommandQuiet runs a command silently, only showing output on error.
// Returns the combined output and error.
func runCommandQuiet(name string, args ...string) (string, error) {
	cmd := exec.Command(name, args...)
	output, err := cmd.CombinedOutput()
	if err != nil {
		// Show the output only on failure
		fmt.Printf("\n%sCommand failed: %s %s%s\n", Red, name, strings.Join(args, " "), Reset)
		fmt.Printf("%s%s%s\n", Dim, string(output), Reset)
	}
	return string(output), err
}

func getPreviewCommand(server PreviewServer, branch string) string {
	if server.Command != "" {
		return strings.ReplaceAll(server.Command, "{branch}", branch)
	}
	// Build SSH command from config fields
	return fmt.Sprintf(
		`ssh %s@%s "ssh -i /home/$USER/.ssh/%s $USER@%s 'sudo osgdeploy --env-name=%s --checkout-branch=%s osgwebserver_deploy --all'"`,
		config.SSHUsername, config.JumpServer, config.SSHKeyName, server.Hostname, server.EnvName, branch,
	)
}

func checkGitConflicts() bool {
	output, _ := runCommandSilent("git", "status", "--porcelain")
	return strings.Contains(output, "UU") || strings.Contains(output, "AA") || strings.Contains(output, "DD")
}

func getCurrentBranch() string {
	output, _ := runCommandSilent("git", "rev-parse", "--abbrev-ref", "HEAD")
	return strings.TrimSpace(output)
}

func isDeployBranch(branchName string) bool {
	// Match pattern like 20241201-something or 20241201-deploy
	matched, _ := regexp.MatchString(`^\d{8}-`, branchName)
	return matched
}

func getMergedBranchesFromLog() []string {
	// Parse git log for merge commits like "Merge origin/branch-name into deploy"
	output, err := runCommandSilent("git", "log", "--oneline", "--merges", "-50")
	if err != nil {
		return nil
	}

	var branches []string
	seen := make(map[string]bool)
	re := regexp.MustCompile(`Merge origin/([^\s]+) into`)

	for _, line := range strings.Split(output, "\n") {
		matches := re.FindStringSubmatch(line)
		if len(matches) > 1 {
			branch := matches[1]
			if !seen[branch] && branch != "master" {
				seen[branch] = true
				branches = append(branches, branch)
			}
		}
	}

	return branches
}

func prompt(message string) string {
	fmt.Print(message)
	reader := bufio.NewReader(os.Stdin)
	input, _ := reader.ReadString('\n')
	return strings.TrimSpace(input)
}

func promptWithDefault(message string, defaultValue string) string {
	rl, err := readline.NewEx(&readline.Config{
		Prompt:          message,
		InterruptPrompt: "^C",
	})
	if err != nil {
		// Fallback to simple prompt
		return prompt(message)
	}
	defer rl.Close()

	// Set the initial buffer with the default value
	rl.WriteStdin([]byte(defaultValue))

	line, err := rl.Readline()
	if err != nil {
		return defaultValue
	}
	return strings.TrimSpace(line)
}

func promptYesNo(message string) bool {
	response := prompt(message + " (y/n): ")
	return strings.ToLower(response) == "y" || strings.ToLower(response) == "yes"
}

func promptManualBranches() []BranchInfo {
	if !promptYesNo("\nAdd any branches manually?") {
		return nil
	}

	var branches []BranchInfo
	fmt.Printf("%sType branch names (empty line to finish):%s\n", Dim, Reset)
	for {
		name := prompt("  Branch: ")
		if name == "" {
			break
		}
		name = strings.TrimPrefix(name, "origin/")
		branches = append(branches, BranchInfo{
			Name:   name,
			Author: "Other",
		})
	}
	return branches
}

func selectBranchesWithFzf(branches []BranchInfo) ([]BranchInfo, error) {
	// Build fzf input with fixed-width columns
	// Truncate branch names to 40 chars to keep alignment
	var fzfInput strings.Builder
	branchMap := make(map[string]BranchInfo)

	for _, b := range branches {
		truncatedName := truncate(b.Name, 40)
		// Use fixed widths: branch (40), author (10), PR# (7), title (remaining)
		line := fmt.Sprintf("%-40s │ %-8s │ #%-5d │ %s", truncatedName, b.Author, b.PRID, truncate(b.PRTitle, 35))
		fzfInput.WriteString(line + "\n")
		branchMap[truncatedName] = b
		// Also map full name in case truncation doesn't happen
		branchMap[b.Name] = b
	}

	header := fmt.Sprintf("%-40s │ %-8s │ %-7s │ %s", "Branch", "Author", "PR#", "Title")
	divider := strings.Repeat("─", 80)

	cmd := exec.Command("fzf", "--multi",
		"--header="+header+"\n"+divider+"\nTAB=select  ENTER=confirm",
		"--bind=tab:toggle,shift-tab:toggle",
		"--prompt=> ",
		"--height=50%",
		"--border=rounded",
		"--ansi",
		"--pointer=>",
		"--marker=*")
	cmd.Stdin = strings.NewReader(fzfInput.String())
	cmd.Stderr = os.Stderr

	output, err := cmd.Output()
	if err != nil {
		if exitErr, ok := err.(*exec.ExitError); ok && exitErr.ExitCode() == 130 {
			return nil, fmt.Errorf("selection cancelled")
		}
		return nil, err
	}

	// Parse selected branches
	var selected []BranchInfo
	lines := strings.Split(strings.TrimSpace(string(output)), "\n")
	for _, line := range lines {
		if line == "" {
			continue
		}
		// Extract branch name (first column before │)
		parts := strings.Split(line, "│")
		if len(parts) > 0 {
			branchName := strings.TrimSpace(parts[0])
			if info, ok := branchMap[branchName]; ok {
				selected = append(selected, info)
			}
		}
	}

	return selected, nil
}

func selectPreviewServer() string {
	if len(config.PreviewServers) == 0 {
		return "skip"
	}

	var options strings.Builder
	for i, server := range config.PreviewServers {
		options.WriteString(fmt.Sprintf("[%d]  %s\n", i+1, server.Name))
	}
	options.WriteString("[x]  skip - don't deploy now")

	cmd := exec.Command("fzf",
		"--header=Select preview server:",
		"--prompt=> ",
		"--height=~10",
		"--border=rounded",
		"--ansi",
		"--no-info")
	cmd.Stdin = strings.NewReader(options.String())
	cmd.Stderr = os.Stderr

	output, err := cmd.Output()
	if err != nil {
		return "skip"
	}

	result := strings.TrimSpace(string(output))
	if strings.Contains(result, "skip") {
		return "skip"
	}

	// Find which server was selected
	for _, server := range config.PreviewServers {
		if strings.Contains(result, server.Name) {
			return server.Name
		}
	}
	return "skip"
}

func selectMode() string {
	options := "[+]  Create new deploy branch\n[~]  Resync existing deploy branch"

	cmd := exec.Command("fzf",
		"--header=What would you like to do?",
		"--prompt=> ",
		"--height=~10",
		"--border=rounded",
		"--ansi",
		"--no-info")
	cmd.Stdin = strings.NewReader(options)
	cmd.Stderr = os.Stderr

	output, err := cmd.Output()
	if err != nil {
		return "create"
	}

	if strings.Contains(string(output), "Resync") {
		return "resync"
	}
	return "create"
}

func truncate(s string, maxLen int) string {
	if len(s) <= maxLen {
		return s
	}
	return s[:maxLen-3] + "..."
}

// getHeadCommit returns the current HEAD commit hash
func getHeadCommit() string {
	output, _ := runCommandSilent("git", "rev-parse", "HEAD")
	return strings.TrimSpace(output)
}

// buildAuthorBranchMap builds a map of author -> []branches from BranchInfo slice
func buildAuthorBranchMap(infos []BranchInfo) map[string][]string {
	result := make(map[string][]string)
	for _, info := range infos {
		result[info.Author] = append(result[info.Author], info.Name)
	}
	return result
}

// buildBranchAuthorMap builds a map of branch -> author from BranchInfo slice
func buildBranchAuthorMap(infos []BranchInfo) map[string]string {
	result := make(map[string]string)
	for _, info := range infos {
		result[info.Name] = info.Author
	}
	return result
}

// lookupAuthorsForBranches resolves authors for branch names using available branch info and metadata
func lookupAuthorsForBranches(branchNames []string, allBranches []BranchInfo, meta *DeployMetadata) map[string][]string {
	// Build lookup from available branch info
	branchToAuthor := make(map[string]string)
	for _, b := range allBranches {
		branchToAuthor[b.Name] = b.Author
	}
	// Also use metadata authors as fallback
	if meta != nil && meta.BranchAuthors != nil {
		for branch, author := range meta.BranchAuthors {
			if _, exists := branchToAuthor[branch]; !exists {
				branchToAuthor[branch] = author
			}
		}
	}

	result := make(map[string][]string)
	for _, name := range branchNames {
		author := branchToAuthor[name]
		if author == "" {
			author = "Unknown"
		}
		result[author] = append(result[author], name)
	}
	return result
}

func removeStaleIndexLock() {
	gitDir, err := runCommandSilent("git", "rev-parse", "--git-dir")
	if err != nil {
		return
	}
	lockPath := filepath.Join(strings.TrimSpace(gitDir), "index.lock")
	if _, err := os.Stat(lockPath); err == nil {
		os.Remove(lockPath)
	}
}

// recoverIndex repairs a corrupted git index by removing the corrupt file,
// clearing any stale lock/merge state, and rebuilding from HEAD.
// Uses "git reset --hard HEAD" to sync both the index AND working tree,
// preventing checkout failures due to a stale working tree.
func recoverIndex() {
	gitDir, err := runCommandSilent("git", "rev-parse", "--git-dir")
	if err != nil {
		return
	}
	dir := strings.TrimSpace(gitDir)

	// Remove corrupt index, lock, and merge state files directly.
	// We can't use "git merge --abort" because it needs a valid index.
	for _, f := range []string{"index", "index.lock", "MERGE_HEAD", "MERGE_MSG", "MERGE_MODE"} {
		os.Remove(filepath.Join(dir, f))
	}

	// Rebuild index AND working tree from HEAD.
	// "read-tree HEAD" only updates the index, leaving the working tree
	// out of sync. "reset --hard HEAD" resets both, so subsequent
	// checkouts won't fail with "local changes would be overwritten".
	runCommandSilent("git", "reset", "--hard", "HEAD")

	// Remove untracked files left behind from previous branch checkouts.
	// Without this, untracked files from feature branches can block
	// subsequent checkouts with "untracked working tree files would be overwritten".
	runCommandSilent("git", "clean", "-fd")
}

// isIndexError checks if git output indicates a transient index error.
func isIndexError(output string) bool {
	lower := strings.ToLower(output)
	return strings.Contains(output, "index.lock") ||
		(strings.Contains(lower, "unable to write") && strings.Contains(lower, "index")) ||
		strings.Contains(lower, "index file smaller than expected")
}

// retryOnIndexError checks if git output indicates a transient index error
// and retries the command up to 3 times with increasing backoff.
func retryOnIndexError(output string, run func() error) error {
	if !isIndexError(output) {
		return fmt.Errorf("non-retryable error")
	}

	delays := []time.Duration{500 * time.Millisecond, 1 * time.Second, 2 * time.Second}
	for _, delay := range delays {
		removeStaleIndexLock()
		recoverIndex()
		time.Sleep(delay)
		removeStaleIndexLock()

		if err := run(); err == nil {
			return nil
		}
	}

	return fmt.Errorf("index error persisted after retries")
}

// runGitQuiet removes any stale index.lock before running a git command quietly.
// Retries once on transient index errors after recovering the index.
func runGitQuiet(args ...string) error {
	removeStaleIndexLock()
	output, err := runCommandQuiet("git", args...)
	if err != nil {
		retryErr := retryOnIndexError(output, func() error {
			_, err := runCommandQuiet("git", args...)
			return err
		})
		if retryErr == nil {
			return nil
		}
		// If retryErr is "non-retryable error", return the original error
	}
	return err
}

// runGitSilent removes any stale index.lock before running a git command silently.
// Retries once on transient index errors after recovering the index.
func runGitSilent(args ...string) (string, error) {
	removeStaleIndexLock()
	output, err := runCommandSilent("git", args...)
	if err != nil {
		var retryOutput string
		retryErr := retryOnIndexError(output, func() error {
			var retryErr error
			retryOutput, retryErr = runCommandSilent("git", args...)
			return retryErr
		})
		if retryErr == nil {
			return retryOutput, nil
		}
	}
	return output, err
}

// indexCooldown gives file watchers (IDE, Spotlight) time to settle after
// git operations that rewrite .git/index.
func indexCooldown() {
	time.Sleep(200 * time.Millisecond)
}

// Background `git fetch origin` state. Started early in main() so the network
// round-trip overlaps with the Bitbucket PR fetch and any user prompts.
var (
	bgFetchDone   chan struct{}
	bgFetchErr    error
	bgFetchOutput string
)

func startBackgroundFetch() {
	if bgFetchDone != nil {
		return
	}
	bgFetchDone = make(chan struct{})
	go func() {
		defer close(bgFetchDone)
		cmd := exec.Command("git", "fetch", "origin")
		output, err := cmd.CombinedOutput()
		bgFetchOutput = string(output)
		bgFetchErr = err
	}()
}

// awaitBackgroundFetch prints a status line, waits for the background fetch to
// finish (or runs one synchronously if none was started), and returns its error.
func awaitBackgroundFetch(label string) error {
	fmt.Printf("%s%s%s", Bold, label, Reset)

	if bgFetchDone == nil {
		_, err := runCommandQuiet("git", "fetch", "origin")
		if err != nil {
			fmt.Printf(" %s✗%s\n", Red, Reset)
			return err
		}
		fmt.Printf(" %s✓%s\n", Green, Reset)
		return nil
	}

	<-bgFetchDone
	if bgFetchErr != nil {
		fmt.Printf(" %s✗%s\n", Red, Reset)
		fmt.Printf("%sCommand failed: git fetch origin%s\n", Red, Reset)
		fmt.Printf("%s%s%s\n", Dim, bgFetchOutput, Reset)
		return bgFetchErr
	}
	fmt.Printf(" %s✓%s\n", Green, Reset)
	return nil
}

// worktreeConflictRe matches git's error when a branch is held by another
// worktree, capturing that worktree's path. Message wording varies by git
// version ("already checked out at" vs "already used by worktree at").
var worktreeConflictRe = regexp.MustCompile(`is already (?:checked out|used by worktree) at '([^']+)'`)

// errMergeConflict is returned by syncAndMergeBranch when a merge stops on
// conflicts, leaving the worktree mid-merge for manual resolution.
var errMergeConflict = errors.New("merge conflict")

func syncAndMergeBranch(branch string, deployBranch string, syncWithMaster bool) error {
	fmt.Printf("%sProcessing: %s%s\n", Cyan, branch, Reset)

	// Checkout the feature branch
	fmt.Printf("  Checking out...")
	emitStep(branch, "checkout", "start")
	var checkoutOutput string
	var checkoutErr error
	// heldAt is set when another worktree has the branch checked out and we are
	// working on a detached copy of origin's branch instead of the branch itself.
	heldAt := ""
	checkoutOutput, checkoutErr = runGitSilent("checkout", branch)
	firstOutput := checkoutOutput
	if checkoutErr != nil {
		// Branch might not exist locally, try to create from origin
		checkoutOutput, checkoutErr = runGitSilent("checkout", "-b", branch, "origin/"+branch)
	}
	if checkoutErr != nil {
		// Try tracking from origin
		checkoutOutput, checkoutErr = runGitSilent("checkout", "--track", "origin/"+branch)
	}
	if checkoutErr != nil {
		// Branch may be held by another worktree (e.g. the main repo checkout)
		if m := worktreeConflictRe.FindStringSubmatch(firstOutput + "\n" + checkoutOutput); m != nil {
			otherPath := m[1]
			if nonInteractive {
				// Nobody to ask, and that worktree may have work in progress, so
				// leave it alone. Nothing below needs the branch itself: origin's
				// copy, checked out detached, merges and pushes just the same.
				heldAt = otherPath
				checkoutOutput, checkoutErr = runGitSilent("checkout", "--detach", "origin/"+branch)
			} else {
				fmt.Printf(" %s✗%s\n", Red, Reset)
				fmt.Printf("  %sBranch is checked out at %s%s\n", Yellow, otherPath, Reset)
				if !promptYesNo("  Detach it there (git checkout --detach) and continue?") {
					emitStep(branch, "checkout", "fail")
					return fmt.Errorf("branch '%s' is checked out at %s — switch to a different branch there first", branch, otherPath)
				}
				fmt.Printf("  Detaching...")
				if out, err := runCommandSilent("git", "-C", otherPath, "checkout", "--detach"); err != nil {
					fmt.Printf(" %s✗%s\n", Red, Reset)
					emitStep(branch, "checkout", "fail")
					return fmt.Errorf("error detaching worktree at %s:\n%s", otherPath, strings.TrimSpace(out))
				}
				fmt.Printf(" %s✓%s\n", Green, Reset)
				fmt.Printf("  Checking out...")
				checkoutOutput, checkoutErr = runGitSilent("checkout", branch)
			}
		}
	}
	if checkoutErr != nil {
		fmt.Printf(" %s✗%s\n", Red, Reset)
		emitStep(branch, "checkout", "fail")
		// Show first attempt's output if it differs — it's usually the most relevant
		detail := strings.TrimSpace(checkoutOutput)
		if first := strings.TrimSpace(firstOutput); first != "" && first != detail {
			detail = first + "\n" + detail
		}
		return fmt.Errorf("error checking out branch %s:\n%s", branch, detail)
	}
	if heldAt != "" {
		fmt.Printf(" %s✓%s %s(checked out at %s, left as is; using origin's copy)%s\n", Green, Reset, Dim, heldAt, Reset)
	} else {
		fmt.Printf(" %s✓%s\n", Green, Reset)
	}
	emitStep(branch, "checkout", "ok")
	indexCooldown()

	// Pull latest from feature branch
	fmt.Printf("  Pulling latest...")
	emitStep(branch, "pull", "start")
	headBefore := getHeadCommit()
	runGitQuiet("pull", "origin", branch)
	headAfter := getHeadCommit()
	if headBefore != headAfter {
		fmt.Printf(" %s✓↓%s\n", Green, Reset)
		emitStep(branch, "pull", "changed")
	} else {
		fmt.Printf(" %s✓%s\n", Green, Reset)
		emitStep(branch, "pull", "ok")
	}

	indexCooldown()

	if syncWithMaster {
		// Merge origin/master into feature branch
		fmt.Printf("  Syncing with master...")
		emitStep(branch, "sync", "start")
		headBefore = getHeadCommit()
		if err := runGitQuiet("merge", "origin/master", "-m", fmt.Sprintf("Merge origin/master into %s", branch)); err != nil {
			if checkGitConflicts() && heldAt != "" {
				// A half-done merge on a detached HEAD is no place to resolve
				// anything; the branch lives in the other worktree, so send the
				// fix there and leave ours clean.
				fmt.Printf(" %s✗%s\n", Red, Reset)
				runGitSilent("merge", "--abort")
				runGitSilent("checkout", deployBranch)
				emitStep(branch, "sync", "fail")
				return fmt.Errorf("master does not merge cleanly into '%s', which is checked out at %s.\nMerge origin/master into it there, push, then run this again", branch, heldAt)
			}
			if checkGitConflicts() {
				fmt.Printf(" %s✗%s\n", Red, Reset)
				emitConflict(branch, "sync")
				fmt.Printf("\n%s╔════════════════════════════════════════════════════════════════╗%s\n", Red, Reset)
				fmt.Printf("%s║  MERGE CONFLICT while syncing with master                      ║%s\n", Red, Reset)
				fmt.Printf("%s║  Branch: %-52s ║%s\n", Red, truncate(branch, 52), Reset)
				fmt.Printf("%s║  Please resolve conflicts manually, then re-run this tool.     ║%s\n", Red, Reset)
				fmt.Printf("%s╚════════════════════════════════════════════════════════════════╝%s\n", Red, Reset)
				return errMergeConflict
			}
			fmt.Printf(" %s✗%s\n", Red, Reset)
			emitStep(branch, "sync", "fail")
			return fmt.Errorf("error syncing with master: %v", err)
		}
		headAfter = getHeadCommit()
		if headBefore != headAfter {
			fmt.Printf(" %s✓↓%s\n", Green, Reset)
			emitStep(branch, "sync", "changed")
		} else {
			fmt.Printf(" %s✓%s\n", Green, Reset)
			emitStep(branch, "sync", "ok")
		}

		indexCooldown()

		// Push synced feature branch to origin
		fmt.Printf("  Pushing to origin...")
		emitStep(branch, "push", "start")
		pushRef := branch
		if heldAt != "" {
			pushRef = "HEAD:refs/heads/" + branch
		}
		output, err := runGitSilent("push", "origin", pushRef)
		if err != nil {
			fmt.Printf(" %s⚠%s %s(could not push, continuing)%s\n", Yellow, Reset, Dim, Reset)
			emitStep(branch, "push", "warn")
		} else if strings.Contains(output, "Everything up-to-date") {
			fmt.Printf(" %s✓%s\n", Green, Reset)
			emitStep(branch, "push", "ok")
		} else {
			fmt.Printf(" %s✓↑%s\n", Green, Reset)
			emitStep(branch, "push", "changed")
		}

		indexCooldown()
	}

	// Return to deploy branch
	fmt.Printf("  Returning to deploy...")
	if err := runGitQuiet("checkout", deployBranch); err != nil {
		fmt.Printf(" %s✗%s\n", Red, Reset)
		emitStep(branch, "merge", "fail")
		return fmt.Errorf("error returning to deploy branch: %v", err)
	}
	fmt.Printf(" %s✓%s\n", Green, Reset)

	indexCooldown()

	// Merge origin/feature-branch into deploy branch
	fmt.Printf("  Merging into deploy...")
	emitStep(branch, "merge", "start")
	headBefore = getHeadCommit()
	if err := runGitQuiet("merge", "origin/"+branch, "-m", fmt.Sprintf("Merge origin/%s into deploy", branch)); err != nil {
		if checkGitConflicts() {
			fmt.Printf(" %s✗%s\n", Red, Reset)
			emitConflict(branch, "merge")
			fmt.Printf("\n%s╔════════════════════════════════════════════════════════════════╗%s\n", Red, Reset)
			fmt.Printf("%s║  MERGE CONFLICT while merging into deploy                      ║%s\n", Red, Reset)
			fmt.Printf("%s║  Branch: %-52s ║%s\n", Red, truncate(branch, 52), Reset)
			fmt.Printf("%s║  Please resolve conflicts manually, then re-run this tool.     ║%s\n", Red, Reset)
			fmt.Printf("%s╚════════════════════════════════════════════════════════════════╝%s\n", Red, Reset)
			return errMergeConflict
		}
		fmt.Printf(" %s✗%s\n", Red, Reset)
		emitStep(branch, "merge", "fail")
		return fmt.Errorf("error merging into deploy: %v", err)
	}
	headAfter = getHeadCommit()
	if headBefore != headAfter {
		fmt.Printf(" %s✓↓%s\n", Green, Reset)
		emitStep(branch, "merge", "changed")
	} else {
		fmt.Printf(" %s✓%s\n", Green, Reset)
		emitStep(branch, "merge", "ok")
	}

	return nil
}

// resyncAll fetches origin and re-merges all previously merged branches into the deploy branch.
// Returns false if there are no branches to resync or an error occurs.
func resyncAll(deployBranch string, branches []BranchInfo) bool {
	meta, err := loadDeployMetadata(deployBranch)
	if err != nil || len(meta.Branches) == 0 {
		fmt.Printf("%sNo previously merged branches found for deploy branch '%s'.%s\n", Yellow, deployBranch, Reset)
		return false
	}

	mergedBranches := meta.Branches

	fmt.Printf("\n%sPreviously merged branches:%s\n", Bold, Reset)
	for _, b := range mergedBranches {
		fmt.Printf("  • %s\n", b)
	}

	fmt.Println()
	if err := awaitBackgroundFetch("Fetching latest from origin..."); err != nil {
		return false
	}

	fmt.Printf("\n%sResyncing %d branches...%s\n", Bold, len(mergedBranches), Reset)
	for i, branch := range mergedBranches {
		fmt.Printf("\n%s[%d/%d]%s ", Cyan, i+1, len(mergedBranches), Reset)
		if err := syncAndMergeBranch(branch, deployBranch, i == 0); err != nil {
			fmt.Printf("\n%s%v%s\n", Red, err, Reset)
			return false
		}
	}

	authorMap := lookupAuthorsForBranches(mergedBranches, branches, meta)
	showCompletionSummary(deployBranch, authorMap)
	offerPreviewDeploy(deployBranch)
	return true
}

func resyncMode(deployBranch string, branches []BranchInfo) {
	fmt.Printf("\n%s%s Resync Mode %s\n", Bold, Cyan, Reset)
	fmt.Printf("%s%s%s\n", Dim, strings.Repeat("─", 50), Reset)
	fmt.Printf("Deploy branch: %s%s%s\n", Yellow, deployBranch, Reset)

	// Get previously merged branches from metadata
	var mergedBranches []string
	meta, err := loadDeployMetadata(deployBranch)
	if err == nil {
		mergedBranches = meta.Branches
	}

	if len(mergedBranches) == 0 {
		fmt.Printf("%sNo previously merged branches found in this deploy branch.%s\n", Yellow, Reset)
		fmt.Printf("Would you like to select branches to add?\n")
		if !promptYesNo("Select new branches?") {
			return
		}
		// Fall through to selection
	} else {
		fmt.Printf("\n%sPreviously merged branches:%s\n", Bold, Reset)
		for _, b := range mergedBranches {
			fmt.Printf("  • %s\n", b)
		}

		fmt.Printf("\n%sOptions:%s\n", Bold, Reset)
		options := "[*]  Resync all   - re-sync all previously merged branches\n[?]  Select some  - choose specific branches to resync\n[+]  Add new      - add additional branches to this deploy"

		cmd := exec.Command("fzf",
			"--header=What would you like to do?",
			"--prompt=> ",
			"--height=~10",
			"--border=rounded",
			"--ansi",
			"--no-info")
		cmd.Stdin = strings.NewReader(options)
		cmd.Stderr = os.Stderr

		output, err := cmd.Output()
		if err != nil {
			fmt.Println("Cancelled.")
			return
		}

		choice := strings.TrimSpace(string(output))

		if strings.Contains(choice, "Resync all") || strings.Contains(choice, "Re-sync all") {
			resyncAll(deployBranch, branches)
			return
		} else if strings.Contains(choice, "Select specific") || strings.Contains(choice, "Select some") {
			// Let user select which of the merged branches to resync
			var branchInfos []BranchInfo
			for _, b := range mergedBranches {
				branchInfos = append(branchInfos, BranchInfo{Name: b, Author: "Previously merged"})
			}

			selected, err := selectBranchesWithFzf(branchInfos)
			if err != nil || len(selected) == 0 {
				fmt.Println("No branches selected.")
				return
			}

			fmt.Println()
			if err := awaitBackgroundFetch("Fetching latest from origin..."); err != nil {
				return
			}

			var branchNames []string
			for i, b := range selected {
				fmt.Printf("\n%s[%d/%d]%s ", Cyan, i+1, len(selected), Reset)
				if err := syncAndMergeBranch(b.Name, deployBranch, i == 0); err != nil {
					fmt.Printf("\n%s%v%s\n", Red, err, Reset)
					return
				}
				branchNames = append(branchNames, b.Name)
			}

			authorMap := lookupAuthorsForBranches(branchNames, branches, meta)
			showCompletionSummary(deployBranch, authorMap)
			offerPreviewDeploy(deployBranch)
			return
		}
		// Fall through to "Add new branches"
	}

	// Add new branches - show fzf with all team PRs
	fmt.Printf("\n%sSelect additional branches to add:%s\n", Bold, Reset)
	selected, err := selectBranchesWithFzf(branches)
	if err != nil {
		selected = nil
	}

	// Offer to add manual branches (from outside the team)
	manualBranches := promptManualBranches()
	selected = append(selected, manualBranches...)

	if len(selected) == 0 {
		fmt.Println("No branches selected.")
		return
	}

	fmt.Println()
	if err := awaitBackgroundFetch("Fetching latest from origin..."); err != nil {
		return
	}

	var branchNames []string
	for i, b := range selected {
		fmt.Printf("\n%s[%d/%d]%s ", Cyan, i+1, len(selected), Reset)
		if err := syncAndMergeBranch(b.Name, deployBranch, true); err != nil {
			fmt.Printf("\n%s%v%s\n", Red, err, Reset)
			return
		}
		branchNames = append(branchNames, b.Name)
	}

	// Save newly added branches to metadata
	newAuthors := buildBranchAuthorMap(selected)
	addBranchesToDeployMetadata(deployBranch, branchNames, newAuthors)

	authorMap := buildAuthorBranchMap(selected)
	showCompletionSummary(deployBranch, authorMap)
	offerPreviewDeploy(deployBranch)
}

func showCompletionSummary(deployBranch string, authorBranches map[string][]string) {
	fmt.Printf("\n%s%s%s\n", Dim, strings.Repeat("─", 50), Reset)
	fmt.Printf("%s✓ Deploy branch '%s' updated!%s\n\n", Green, deployBranch, Reset)

	fmt.Printf("%sBranches included:%s\n", Bold, Reset)

	var authors []string
	for author := range authorBranches {
		authors = append(authors, author)
	}
	sort.Strings(authors)

	for _, author := range authors {
		fmt.Printf("\n%s%s%s\n", Yellow, author, Reset)
		for _, b := range authorBranches[author] {
			fmt.Printf("- %s\n", b)
		}
	}
}

// checkoutDeployBranch checks out the deploy branch in the worktree: from origin
// when there is no local copy yet, otherwise the local copy reset to match origin.
// A local copy that was never pushed (a create that stopped on a conflict) is
// kept as is, so the merges already made are not lost.
func checkoutDeployBranch(deployBranch string) bool {
	fmt.Printf("Checking out deploy branch '%s'...", deployBranch)
	_, err := runGitSilent("checkout", "-b", deployBranch, "origin/"+deployBranch)
	if err != nil {
		// Branch might already exist locally in the worktree
		if err := runGitQuiet("checkout", deployBranch); err != nil {
			fmt.Printf(" %s✗%s\n", Red, Reset)
			fmt.Printf("%sError: Could not checkout deploy branch '%s'%s\n", Red, deployBranch, Reset)
			return false
		}
		if gitRefExists("refs/remotes/origin/" + deployBranch) {
			runGitQuiet("reset", "--hard", "origin/"+deployBranch)
		}
	}
	fmt.Printf(" %s✓%s\n", Green, Reset)
	return true
}

func gitRefExists(ref string) bool {
	_, err := runCommandSilent("git", "rev-parse", "--verify", "--quiet", ref)
	return err == nil
}

func pushDeployBranch(deployBranch string) bool {
	fmt.Printf("\nPushing deploy branch to origin...")
	if _, err := runCommandQuiet("git", "push", "-u", "origin", deployBranch); err != nil {
		fmt.Printf(" %s✗%s\n", Red, Reset)
		return false
	}
	fmt.Printf(" %s✓%s\n", Green, Reset)
	return true
}

func offerPreviewDeploy(deployBranch string) {
	// Always push to origin first
	if !pushDeployBranch(deployBranch) {
		return
	}

	if len(config.PreviewServers) == 0 {
		fmt.Printf("\n%s%sDone!%s\n\n", Bold, Green, Reset)
		return
	}

	fmt.Printf("\n%sDeploy to preview server?%s\n", Bold, Reset)
	serverName := selectPreviewServer()

	if serverName != "skip" {
		// Find the server config
		var server PreviewServer
		for _, s := range config.PreviewServers {
			if s.Name == serverName {
				server = s
				break
			}
		}

		fmt.Printf("\nDeploying to %s%s%s preview server...\n", Cyan, serverName, Reset)
		fmt.Printf("%sOutput shown below:%s\n", Dim, Reset)
		fmt.Printf("%s%s%s\n", Dim, strings.Repeat("─", 50), Reset)

		deployCmd := getPreviewCommand(server, deployBranch)

		// Run the deploy command
		if err := runCommand("sh", "-c", deployCmd); err != nil {
			fmt.Printf("%sWarning: Deploy command may have failed: %v%s\n", Yellow, err, Reset)
		}
		fmt.Printf("%s%s%s\n", Dim, strings.Repeat("─", 50), Reset)
	}

	fmt.Printf("\n%s%sDone!%s\n\n", Bold, Green, Reset)
}

func createMode(branches []BranchInfo, prsByMember map[string][]PullRequest) {
	// Step 1: Show PR overview first
	fmt.Printf("\n%sStep 1: Current Team PRs%s\n", Bold, Reset)
	displayPROverview(prsByMember)

	// Step 2: Get deploy branch name
	today := time.Now().Format("20060102")
	datePrefix := today + "-"
	fmt.Printf("%sStep 2: Deploy Branch Name%s\n", Bold, Reset)
	fmt.Printf("Format: %s<description> (e.g., %smy-feature)\n", datePrefix, datePrefix)
	branchName := promptWithDefault("Branch name: ", datePrefix)
	if branchName == "" || branchName == datePrefix {
		branchName = datePrefix + "deploy"
	}

	// Step 3: Fetch and update origin/master
	fmt.Println()
	if err := awaitBackgroundFetch("Step 3: Fetching latest from origin..."); err != nil {
		fmt.Printf("%sError fetching from origin: %v%s\n", Red, err, Reset)
		os.Exit(1)
	}

	// Step 4: Create deploy branch from origin/master
	fmt.Printf("\n%sStep 4: Creating deploy branch from origin/master...%s", Bold, Reset)
	if _, err := runCommandQuiet("git", "checkout", "-b", branchName, "origin/master"); err != nil {
		fmt.Printf(" %s✗%s\n", Red, Reset)
		fmt.Println("The branch may already exist. Try a different name.")
		os.Exit(1)
	}
	fmt.Printf(" %s✓%s\n", Green, Reset)
	fmt.Printf("  Branch: %s%s%s\n", Cyan, branchName, Reset)

	// Step 5: Select branches with fzf
	fmt.Printf("\n%sStep 5: Select branches to include%s\n", Bold, Reset)
	selectedBranches, err := selectBranchesWithFzf(branches)
	if err != nil {
		fmt.Printf("%sSelection cancelled%s\n", Yellow, Reset)
		_, _ = runCommandQuiet("git", "checkout", "master")
		_, _ = runCommandQuiet("git", "branch", "-D", branchName)
		os.Exit(1)
	}

	// Offer to add manual branches (from outside the team)
	manualBranches := promptManualBranches()
	selectedBranches = append(selectedBranches, manualBranches...)

	if len(selectedBranches) == 0 {
		fmt.Printf("%sNo branches selected%s\n", Yellow, Reset)
		_, _ = runCommandQuiet("git", "checkout", "master")
		_, _ = runCommandQuiet("git", "branch", "-D", branchName)
		os.Exit(0)
	}

	fmt.Printf("\n%sSelected %d branches:%s\n", Green, len(selectedBranches), Reset)
	for _, b := range selectedBranches {
		fmt.Printf("  • %s (%s)\n", b.Name, b.Author)
	}

	if !promptYesNo("\nProceed with merging these branches?") {
		_, _ = runCommandQuiet("git", "checkout", "master")
		_, _ = runCommandQuiet("git", "branch", "-D", branchName)
		fmt.Println("Cancelled.")
		os.Exit(0)
	}

	// Step 6: Process each selected branch
	fmt.Printf("\n%sStep 6: Processing branches...%s\n", Bold, Reset)
	mergedBranches := make(map[string][]string) // author -> branches
	var allBranchNames []string
	for _, branch := range selectedBranches {
		allBranchNames = append(allBranchNames, branch.Name)
	}

	// Save metadata now so branches are remembered if a merge fails
	branchAuthors := buildBranchAuthorMap(selectedBranches)
	saveDeployMetadata(branchName, allBranchNames, branchAuthors)

	for i, branch := range selectedBranches {
		fmt.Printf("\n%s[%d/%d]%s ", Cyan, i+1, len(selectedBranches), Reset)
		if err := syncAndMergeBranch(branch.Name, branchName, false); err != nil {
			fmt.Printf("\n%s%v%s\n", Red, err, Reset)
			os.Exit(1)
		}
		mergedBranches[branch.Author] = append(mergedBranches[branch.Author], branch.Name)
	}

	// Step 7: Summary
	showCompletionSummary(branchName, mergedBranches)

	// Step 8: Deploy to preview
	fmt.Printf("\n%sStep 7: Deploy to preview server?%s\n", Bold, Reset)
	offerPreviewDeploy(branchName)
}

func editTeamMembers() {
	fmt.Printf("\n%s%s Edit Team Members %s\n", Bold, Cyan, Reset)
	fmt.Printf("%s%s%s\n\n", Dim, strings.Repeat("─", 50), Reset)

	if !configExists() {
		fmt.Printf("%sNo configuration found. Run 'deploy-builder --setup' first.%s\n", Yellow, Reset)
		return
	}

	if err := loadConfig(); err != nil {
		fmt.Printf("%sError loading config: %v%s\n", Red, err, Reset)
		return
	}

	// Load env for API access
	loadEnvFile()

	if len(config.Team) > 0 {
		fmt.Printf("%sCurrent team members:%s\n", Bold, Reset)
		for _, m := range config.Team {
			fmt.Printf("  • %s\n", m.Name)
		}
		fmt.Println()
	}

	fmt.Printf("Fetching PR authors from %s/%s...\n", config.Workspace, config.RepoSlug)

	authors, err := fetchRecentPRAuthors(config.Workspace, config.RepoSlug, config.Username)
	if err != nil {
		fmt.Printf("%sError fetching authors: %v%s\n", Red, err, Reset)
		return
	}

	if len(authors) == 0 {
		fmt.Printf("%sNo PR authors found.%s\n", Yellow, Reset)
		return
	}

	fmt.Printf("Found %d authors. Select your team members:\n\n", len(authors))
	config.Team = selectTeamMembersWithFzf(authors)

	if len(config.Team) == 0 {
		fmt.Printf("%sNo team members selected.%s\n", Yellow, Reset)
		return
	}

	if err := saveConfig(); err != nil {
		fmt.Printf("%sError saving config: %v%s\n", Red, err, Reset)
		return
	}

	fmt.Printf("\n%s✓ Updated team members:%s\n", Green, Reset)
	for _, m := range config.Team {
		fmt.Printf("  • %s\n", m.Name)
	}
	fmt.Println()
}

func promptPreviewServers() {
	fmt.Printf("\n%sSSH Connection%s\n", Bold, Reset)
	config.SSHUsername = prompt("SSH username (e.g. osg_jacksonk): ")
	config.JumpServer = prompt("Jump server hostname: ")
	config.SSHKeyName = prompt("SSH key filename (in ~/.ssh/): ")

	fmt.Printf("\n%sServers%s\n", Bold, Reset)
	fmt.Printf("%sFor each server, enter the env name and deploy hostname.%s\n\n", Dim, Reset)

	config.PreviewServers = []PreviewServer{}
	for {
		name := prompt("Server name (empty to finish): ")
		if name == "" {
			break
		}

		envName := prompt("  Env name (e.g. preview-ui-history): ")
		hostname := prompt("  Deploy hostname: ")

		config.PreviewServers = append(config.PreviewServers, PreviewServer{
			Name:     name,
			EnvName:  envName,
			Hostname: hostname,
		})
		fmt.Printf("%s✓ Added '%s'%s\n\n", Green, name, Reset)
	}

	if len(config.PreviewServers) > 0 {
		fmt.Printf("\n%sGenerated commands:%s\n", Dim, Reset)
		for _, s := range config.PreviewServers {
			fmt.Printf("  %s%s%s: %s\n", Cyan, s.Name, Reset, getPreviewCommand(s, "{branch}"))
		}
	}
}

func editPreviewServers() {
	fmt.Printf("\n%s%s Edit Preview Servers %s\n", Bold, Cyan, Reset)
	fmt.Printf("%s%s%s\n\n", Dim, strings.Repeat("─", 50), Reset)

	if !configExists() {
		fmt.Printf("%sNo configuration found. Run 'deploy-builder --setup' first.%s\n", Yellow, Reset)
		return
	}

	if err := loadConfig(); err != nil {
		fmt.Printf("%sError loading config: %v%s\n", Red, err, Reset)
		return
	}

	if len(config.PreviewServers) > 0 {
		fmt.Printf("%sCurrent preview servers:%s\n", Bold, Reset)
		for _, s := range config.PreviewServers {
			fmt.Printf("  • %s%s%s → %s\n", Cyan, s.Name, Reset, getPreviewCommand(s, "{branch}"))
		}
		fmt.Println()

		if !promptYesNo("Replace existing preview servers?") {
			fmt.Println("Cancelled.")
			return
		}
	}

	promptPreviewServers()

	if err := saveConfig(); err != nil {
		fmt.Printf("%sError saving config: %v%s\n", Red, err, Reset)
		return
	}

	fmt.Printf("\n%s✓ Updated preview servers.%s\n\n", Green, Reset)
}

func printUsage() {
	fmt.Printf("\n%s%s Deploy Branch Builder %s\n", Bold, Cyan, Reset)
	fmt.Printf("%s%s%s\n\n", Dim, strings.Repeat("─", 50), Reset)
	fmt.Println("Usage: deploy-builder [options]")
	fmt.Println()
	fmt.Println("Options:")
	fmt.Println("  --clean-worktree  Remove and recreate the worktree")
	fmt.Println("  -rs <branch>      Resync all branches on deploy branch (fast path)")
	fmt.Println("  --setup           Run configuration setup")
	fmt.Println("  --team            Edit team members")
	fmt.Println("  --preview         Edit preview server commands")
	fmt.Println("  --config          Show current configuration")
	fmt.Println("  --help            Show this help message")
	fmt.Println()
	fmt.Println("Non-interactive (used by the team-prs dashboard):")
	fmt.Println("  apply             Build from a JSON spec on stdin:")
	fmt.Println("                    {\"action\": \"create|add|resync\", \"deploy_branch\": \"...\",")
	fmt.Println("                     \"branches\": [{\"name\": \"...\", \"author\": \"...\"}]}")
	fmt.Println("  --events-fd <n>   With apply, write JSON progress events to this file descriptor")
	fmt.Println("  deploys           Print known deploy branches as JSON, newest first")
	fmt.Println()
	fmt.Println("Worktree mode is always on — the main repo is never modified.")
	fmt.Println()
	fmt.Println("Examples:")
	fmt.Println("  deploy-builder                Interactive mode (continue recent or create)")
	fmt.Println("  deploy-builder -rs 20260427-my-deploy")
	fmt.Println("                                Resync all branches (fast path for CI)")
	fmt.Println()
}

func showConfig() {
	if !configExists() {
		fmt.Printf("%sNo configuration found. Run 'deploy-builder --setup' to create one.%s\n", Yellow, Reset)
		return
	}

	if err := loadConfig(); err != nil {
		fmt.Printf("%sError loading config: %v%s\n", Red, err, Reset)
		return
	}

	fmt.Printf("\n%s%s Current Configuration %s\n", Bold, Cyan, Reset)
	fmt.Printf("%s%s%s\n\n", Dim, strings.Repeat("─", 50), Reset)

	fmt.Printf("%sConfig file:%s %s\n\n", Bold, Reset, getConfigPath())

	fmt.Printf("%sBitbucket:%s\n", Bold, Reset)
	fmt.Printf("  Workspace: %s\n", config.Workspace)
	fmt.Printf("  Repository: %s\n", config.RepoSlug)
	fmt.Printf("  Username: %s\n", config.Username)

	fmt.Printf("\n%sTeam Members:%s\n", Bold, Reset)
	for _, m := range config.Team {
		fmt.Printf("  • %s (%s: %s)\n", m.Name, m.QueryType, m.Query)
	}

	if len(config.PreviewServers) > 0 {
		fmt.Printf("\n%sPreview SSH:%s\n", Bold, Reset)
		fmt.Printf("  Username: %s\n", config.SSHUsername)
		fmt.Printf("  Jump server: %s\n", config.JumpServer)
		fmt.Printf("  SSH key: ~/.ssh/%s\n", config.SSHKeyName)
		fmt.Printf("\n%sPreview Servers:%s\n", Bold, Reset)
		for _, s := range config.PreviewServers {
			cmd := getPreviewCommand(s, "{branch}")
			fmt.Printf("  • %s%s%s → %s\n", Cyan, s.Name, Reset, cmd)
		}
	}
	fmt.Println()
}

func main() {
	// Load .env file if it exists
	loadEnvFile()

	// Phase 1: Collect all flags
	var mode string // "", "resync", "setup", "team", "preview", "config", "help"
	var resyncBranch string

	// Worktree mode is always on; -w is accepted as a no-op for backwards compat
	useWorktree = true

	for i := 1; i < len(os.Args); i++ {
		arg := os.Args[i]
		switch arg {
		case "-w":
			// no-op: worktree is now the default
		case "--clean-worktree":
			cleanWorktree = true
		case "-rs", "--resync":
			mode = "resync"
			// Check for optional positional arg (deploy branch name)
			if i+1 < len(os.Args) && !strings.HasPrefix(os.Args[i+1], "-") {
				i++
				resyncBranch = os.Args[i]
			}
		case "--setup":
			mode = "setup"
		case "--team":
			mode = "team"
		case "--preview":
			mode = "preview"
		case "--config":
			mode = "config"
		case "--help", "-h":
			mode = "help"
		case "apply":
			mode = "apply"
		case "deploys":
			mode = "deploys"
		case "--events-fd":
			if i+1 < len(os.Args) {
				i++
				openEvents(os.Args[i])
			}
		}
	}

	// Phase 2: Handle non-git modes (no config/worktree needed)
	switch mode {
	case "setup":
		runSetup()
		return
	case "team":
		editTeamMembers()
		return
	case "preview":
		editPreviewServers()
		return
	case "config":
		showConfig()
		return
	case "help":
		printUsage()
		return
	case "deploys":
		listDeploys()
		return
	case "apply":
		if !applyMain() {
			os.Exit(1)
		}
		return
	}

	fmt.Printf("\n%s%s Deploy Branch Builder %s\n", Bold, Cyan, Reset)
	fmt.Printf("%s%s%s\n", Dim, strings.Repeat("─", 50), Reset)

	// Phase 3: Load config, setup worktree, handle git modes

	// Check for config
	if !configExists() {
		fmt.Printf("%sNo configuration found.%s\n\n", Yellow, Reset)
		fmt.Println("Run initial setup to configure the tool.")
		if promptYesNo("Run setup now?") {
			runSetup()
			fmt.Println("\nConfiguration complete. Run deploy-builder again to start.")
		}
		return
	}

	// Load config
	if err := loadConfig(); err != nil {
		fmt.Printf("%sError loading config: %v%s\n", Red, err, Reset)
		fmt.Println("Run 'deploy-builder --setup' to reconfigure.")
		os.Exit(1)
	}

	// Check we're in a git repo (before worktree setup)
	if _, err := runCommandSilent("git", "rev-parse", "--show-toplevel"); err != nil {
		fmt.Printf("%sError: Not in a git repository%s\n", Red, Reset)
		os.Exit(1)
	}

	// Always use worktree to keep main repo untouched
	setupWorktree()

	// Kick off `git fetch origin` in the background so it overlaps with the
	// Bitbucket PR fetch, mode selection, and any subsequent prompts.
	startBackgroundFetch()

	// Handle explicit -rs flag (fast path for CI/scripts)
	if mode == "resync" {
		var deployBranch string
		if resyncBranch != "" {
			deployBranch = resyncBranch
		} else {
			deployBranch = getCurrentBranch()
		}

		if !isDeployBranch(deployBranch) {
			fmt.Printf("%sError: '%s' is not a deploy branch.%s\n", Red, deployBranch, Reset)
			fmt.Printf("Usage: deploy-builder -rs <deploy-branch>\n")
			os.Exit(1)
		}

		if !checkoutDeployBranch(deployBranch) {
			os.Exit(1)
		}

		fmt.Printf("Fetching team PRs from Bitbucket...\n")
		branches, _, err := fetchAllTeamBranches()
		if err != nil {
			fmt.Printf("%sError fetching PRs: %v%s\n", Red, err, Reset)
			os.Exit(1)
		}
		if !resyncAll(deployBranch, branches) {
			os.Exit(1)
		}
		return
	}

	// Interactive mode: check for recent deploy branch
	recentDeploy := findMostRecentDeploy()

	if recentDeploy != nil && len(recentDeploy.Branches) > 0 {
		choice := selectCreateOrResync(recentDeploy)

		if choice == "resync" {
			deployBranch := recentDeploy.DeployBranch

			if !checkoutDeployBranch(deployBranch) {
				os.Exit(1)
			}

			// Fetch team PRs for the interactive resync menu
			fmt.Printf("Fetching team PRs from Bitbucket...\n")
			branches, _, err := fetchAllTeamBranches()
			if err != nil {
				fmt.Printf("%sError fetching PRs: %v%s\n", Red, err, Reset)
				os.Exit(1)
			}

			resyncMode(deployBranch, branches)
			return
		}
		// User chose create — fall through
	}

	// Create mode: fetch team PRs and create new deploy branch
	fmt.Printf("Fetching team PRs from Bitbucket...\n")
	branches, prsByMember, err := fetchAllTeamBranches()
	if err != nil {
		fmt.Printf("%sError fetching PRs: %v%s\n", Red, err, Reset)
		os.Exit(1)
	}

	if len(branches) == 0 {
		fmt.Printf("%sNo open PRs found for team members%s\n", Yellow, Reset)
		os.Exit(0)
	}

	fmt.Printf("Found %d open PRs\n", len(branches))

	createMode(branches, prsByMember)
}
