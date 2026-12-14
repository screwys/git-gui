package publish

import (
	"fmt"
	"strings"
)

// Branch is one of the checkout's open branches: a parent of its working copy until it merges.
type Branch struct {
	Name   string
	Behind []string // the open branches it builds on
	Files  []string // the files its own commits change
	Pushed bool
}

// Queued reports a branch that waits for the branches below it to merge: git-gui-daemon publishes
// it once they do.
func (b Branch) Queued() bool { return !b.Pushed && len(b.Behind) > 0 }

// Branches lists the checkout's open branches.
func Branches(root, base string) []Branch {
	trunk := trunkOf(base)
	listed, _ := names(root, fmt.Sprintf("(%s..@) & bookmarks()", trunk))
	var out []Branch
	for _, name := range listed {
		out = append(out, branchOf(root, name, trunk))
	}
	return out
}

// branchOf describes the branch name: the branches it builds on and the files of its own commits.
func branchOf(root, name, trunk string) Branch {
	behind := below(root, name, trunk)
	changed, _ := files(root, own(name, behind, trunk))
	pushed := forkNumber(name) != 0 || exists(root, remote(name, "origin"))
	return Branch{Name: name, Behind: behind, Files: changed, Pushed: pushed}
}

// below lists the open branches name builds on: those whose bookmark it descends from, and those
// whose own commits it holds, as it does once such a branch moved on past the commit it was built on,
// such as a merge of the base GitHub added that the working copy is not on.
// What name pushed is its own, though a branch built on it holds that too once name moved on.
// What another open branch pushed is its own too: two branches built on a third hold its commits,
// not each other's.
func below(root, name, trunk string) []string {
	out, _ := ancestors(root, name, trunk)
	others, _ := names(root, fmt.Sprintf("(bookmarks() ~ ::%s) ~ ::%s ~ %s::", trunk, bookmark(name), bookmark(name)))
	for _, other := range others {
		theirs, _ := ancestors(root, other, trunk)
		pushed := fmt.Sprintf("::%s ~ ::%s", remote(name, "origin"), remote(other, "origin"))
		for _, b := range others {
			if b != other {
				pushed += " | ::" + remote(b, "origin")
			}
		}
		if exists(root, fmt.Sprintf("roots((%s) ~ (%s)) & ::%s", own(other, theirs, trunk), pushed, bookmark(name))) {
			out = append(out, other)
		}
	}
	return out
}

// ancestors lists the open branches whose bookmark name descends from.
func ancestors(root, name, trunk string) ([]string, error) {
	return names(root, fmt.Sprintf("(::%s ~ ::%s ~ %s) & bookmarks()", bookmark(name), trunk, bookmark(name)))
}

// own is the revset of a branch's commits above the branches it builds on.
func own(branch string, behind []string, trunk string) string {
	below := []string{"none()"}
	for _, b := range behind {
		below = append(below, bookmark(b))
	}
	return fmt.Sprintf("(::%s ~ ::%s) ~ ::(%s)", bookmark(branch), trunk, strings.Join(below, " | "))
}

// Dequeue drops a queued publish; its edits stay in the checkout, uncommitted.
func Dequeue(root, base, branch string) error {
	c, err := Open(root)
	if err != nil {
		return err
	}
	trunk := trunkOf(base)
	revset := own(branch, below(root, branch, trunk), trunk)
	if err := c.returning(branch, revset, func() error { return jjRun(root, "abandon", "--restore-descendants", revset) }); err != nil {
		return err
	}
	_ = gitRun(root, nil, "update-ref", "-d", publishedRefs+branch)
	c.forgetPublishers(branch)
	return nil
}
