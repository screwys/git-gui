package daemon

import (
	"encoding/json"
	"os/exec"
	"strings"
)

// bootedImage reads the booted deployment's image as a GitHub repository (owner/name), for an
// image on ghcr.io, and the digest staged for the next boot.
func bootedImage() (repo, staged string) {
	out, err := exec.Command("rpm-ostree", "status", "--json").Output()
	if err != nil {
		return "", ""
	}
	var status struct {
		Deployments []struct {
			Booted bool   `json:"booted"`
			Staged bool   `json:"staged"`
			Image  string `json:"container-image-reference"`
			Digest string `json:"container-image-reference-digest"`
		} `json:"deployments"`
	}
	if json.Unmarshal(out, &status) != nil {
		return "", ""
	}
	for _, d := range status.Deployments {
		switch {
		case d.Staged:
			staged = d.Digest
		case d.Booted:
			_, ref, _ := strings.Cut(d.Image, "docker://ghcr.io/")
			ref, _, _ = strings.Cut(ref, "@")
			ref, _, _ = strings.Cut(ref, ":")
			if strings.Count(ref, "/") == 1 {
				repo = ref
			}
		}
	}
	return repo, staged
}

// updateOS runs the update the system's timer runs, with its AutomaticUpdatePolicy, when repo
// builds the booted image, so a push whose checks passed reaches this machine without waiting for
// the timer. rpm-ostree checks the image's signature against the containers policy.
func updateOS(repo string) {
	booted, before := bootedImage()
	if !strings.EqualFold(booted, repo) {
		return
	}
	out, err := exec.Command("rpm-ostree", "upgrade", "--quiet", "--trigger-automatic-update-policy").CombinedOutput()
	if err != nil {
		notify("critical", repo+": system update failed",
			strings.TrimSpace(string(out)))
		return
	}
	if _, after := bootedImage(); after != "" && after != before {
		notify("normal", repo+": system update staged", "Reboot to apply it.")
	}
}
