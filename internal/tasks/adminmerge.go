package tasks

import (
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"

	"github.com/screwys/git-gui/internal/git"
)

const adminMergeUsage = `Usage: git-gui admin-merge NUMBER  (in the repository's checkout)

Lands an open PR now, past its checks and the merge queue, as a merge commit like the queue's, for
when a runner is down. A PR already in the merge queue is taken out first, since gh merges only
one that is not. Needs the right to bypass the base branch's rules.
`

// AdminMerge is "git-gui admin-merge NUMBER": dequeue the PR if it is queued, then merge it with
// administrator privileges.
func AdminMerge(args []string) int {
	repo := git.RemoteSlug(".")
	if len(args) != 1 || repo == "" || strings.HasPrefix(args[0], "-") {
		fmt.Print(adminMergeUsage)
		return 2
	}
	number, err := strconv.Atoi(strings.TrimPrefix(args[0], "#"))
	if err != nil || number <= 0 {
		fmt.Print(adminMergeUsage)
		return 2
	}
	owner, name, _ := strings.Cut(repo, "/")
	view := exec.Command("gh", "api", "graphql", "-F", "number="+strconv.Itoa(number), "-f", "owner="+owner, "-f", "name="+name,
		"-f", "query=query($owner: String!, $name: String!, $number: Int!) { repository(owner: $owner, name: $name) { pullRequest(number: $number) { id state isInMergeQueue } } }",
		"--jq", ".data.repository.pullRequest")
	view.Stderr = os.Stderr
	out, err := view.Output()
	var pr struct {
		ID             string
		State          string
		IsInMergeQueue bool
	}
	if err == nil {
		err = json.Unmarshal(out, &pr)
	}
	if err != nil {
		fmt.Printf("#%d: %v\n", number, err)
		return 1
	}
	if pr.State != "OPEN" {
		fmt.Printf("#%d is %s\n", number, strings.ToLower(pr.State))
		return 1
	}
	if pr.IsInMergeQueue {
		if err := ghCommand("api", "graphql", "-f", "query=mutation($id: ID!) { dequeuePullRequest(input: {id: $id}) { clientMutationId } }",
			"-f", "id="+pr.ID, "--silent"); err != nil {
			fmt.Printf("#%d: could not take it out of the merge queue: %v\n", number, err)
			return 1
		}
		fmt.Printf("Took #%d out of the merge queue.\n", number)
	}
	if err := ghCommand("pr", "merge", strconv.Itoa(number), "--repo", repo, "--admin", "--merge"); err != nil {
		fmt.Printf("#%d: admin merge failed: %v\n", number, err)
		return 1
	}
	fmt.Printf("#%d merged.\n", number)
	return 0
}

func ghCommand(args ...string) error {
	cmd := exec.Command("gh", args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	return cmd.Run()
}
