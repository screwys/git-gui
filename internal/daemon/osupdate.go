package daemon

import (
	"encoding/json"
	"errors"
	"os/exec"
	"strings"
)

// updateOS stages the new image when repo builds the booted one, so a push whose checks passed
// reaches this machine without waiting for the update timer.
func updateOS(repo string) {
	out, err := exec.Command("rpm-ostree", "status", "--booted", "--json").Output()
	var status struct {
		Deployments []struct {
			Image string `json:"container-image-reference"`
		} `json:"deployments"`
	}
	if err != nil || json.Unmarshal(out, &status) != nil || len(status.Deployments) == 0 {
		return
	}
	_, image, _ := strings.Cut(status.Deployments[0].Image, "docker://ghcr.io/")
	image, _, _ = strings.Cut(image, "@")
	image, _, _ = strings.Cut(image, ":")
	if !strings.EqualFold(image, repo) {
		return
	}
	out, err = exec.Command("rpm-ostree", "upgrade", "--quiet", "--unchanged-exit-77").CombinedOutput()
	var exit *exec.ExitError
	switch {
	case err == nil:
		notify("normal", repo+": system update staged", "Reboot to apply it.")
	case !errors.As(err, &exit) || exit.ExitCode() != 77: // 77: no new image
		notify("critical", repo+": system update failed", strings.TrimSpace(string(out)))
	}
}
