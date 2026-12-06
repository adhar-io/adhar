package adharplatform

// The `devcontainer` workspace builds its container with envbuilder
// (ghcr.io/coder/envbuilder) INSIDE the workspace pod, unprivileged. Before
// building, envbuilder 1.3.0 bind-mounts every READ-ONLY mount of its
// container to /.envbuilder/mnt and unmounts the original
// (internal/ebutil/remount.go, TempRemount) — unless the mount point starts
// with one of ENVBUILDER_IGNORE_PATHS (or /dev, /proc, /sys, the workspace
// folder, the layer cache). An unprivileged container may not mount, so any
// read-only mount outside those prefixes kills every start:
//
//   error: temp remount: temp remount: bind mount /opt/adhar/gitea =>
//   /.envbuilder/mnt/opt/adhar/gitea: permission denied
//
// which is what the platform-issued Gitea credential (a Secret, read-only by
// construction) and its helper (a ConfigMap) did to every devcontainer
// workspace on 2026-12-06. Reproduced with the real 1.3.0 image in docker
// ("operation not permitted" without AppArmor), and fixed by ignoring
// /opt/adhar: the same container then built, kept both mounts, read the
// credential as root and as the devcontainer user, and saw a rotated token
// without a restart.

import (
	"regexp"
	"strings"
	"testing"
)

// hclBlock returns the brace-balanced block opened by the first match of
// `open` (a regexp ending at the opening brace) in src, from that brace.
func hclBlock(t *testing.T, src, open string) string {
	t.Helper()
	loc := regexp.MustCompile(open).FindStringIndex(src)
	if loc == nil {
		t.Fatalf("no block matching %q", open)
	}
	depth := 0
	for i := loc[1] - 1; i < len(src); i++ {
		switch src[i] {
		case '{':
			depth++
		case '}':
			depth--
			if depth == 0 {
				return src[loc[1]-1 : i+1]
			}
		}
	}
	t.Fatalf("block %q never closes", open)
	return ""
}

func TestDevcontainerBuilderLeavesReadOnlyMountsAlone(t *testing.T) {
	mainTF, _, _ := coderDevcontainerTemplate(t)
	tf := withoutComments(mainTF)

	// The pod's volumes, by kind: Secret, ConfigMap, projected and downward
	// API volumes are mounted read-only by the kubelet whatever the mount says.
	readOnlyKind := map[string]bool{}
	for _, m := range regexp.MustCompile(`volume \{\s*name\s*=\s*"([^"]+)"\s*(\w+)\s*\{`).FindAllStringSubmatch(tf, -1) {
		switch m[2] {
		case "secret", "config_map", "projected", "downward_api":
			readOnlyKind[m[1]] = true
		}
	}

	// The envbuilder container (not the init container, which is a plain image).
	dev := hclBlock(t, tf, `\n\s+container \{`)
	if !strings.Contains(dev, "image             = local.envbuilder_image") && !regexp.MustCompile(`image\s*=\s*local\.envbuilder_image`).MatchString(dev) {
		t.Fatal("the first `container` block is not the envbuilder one; the guard must look at the container envbuilder runs in")
	}

	ignore := regexp.MustCompile(`name\s*=\s*"ENVBUILDER_IGNORE_PATHS"\s*value\s*=\s*"([^"]*)"`).FindStringSubmatch(dev)
	if ignore == nil {
		t.Fatal("the envbuilder container sets no ENVBUILDER_IGNORE_PATHS")
	}
	prefixes := strings.Split(ignore[1], ",")
	// Setting the variable REPLACES envbuilder's defaults (options/defaults.go).
	for _, def := range []string{"/var/run", "/product_uuid", "/product_name"} {
		found := false
		for _, p := range prefixes {
			if p == def {
				found = true
			}
		}
		if !found {
			t.Errorf("ENVBUILDER_IGNORE_PATHS dropped envbuilder's default %s: setting the variable replaces the defaults, so they must be repeated", def)
		}
	}

	mounts := regexp.MustCompile(`volume_mount \{([^}]*)\}`).FindAllStringSubmatch(dev, -1)
	if len(mounts) == 0 {
		t.Fatal("the envbuilder container mounts nothing; expected at least the home volume and the Gitea credential")
	}
	checked := 0
	for _, m := range mounts {
		path := regexp.MustCompile(`mount_path\s*=\s*"([^"]+)"`).FindStringSubmatch(m[1])
		name := regexp.MustCompile(`name\s*=\s*"([^"]+)"`).FindStringSubmatch(m[1])
		if path == nil || name == nil {
			t.Fatalf("a volume_mount without a literal mount_path/name: %s", m[1])
		}
		ro := regexp.MustCompile(`read_only\s*=\s*true`).MatchString(m[1]) || readOnlyKind[name[1]]
		if !ro {
			continue
		}
		checked++
		covered := false
		for _, p := range prefixes {
			// envbuilder's own test: strings.HasPrefix(mountPoint, prefix).
			if p != "" && strings.HasPrefix(path[1], p) {
				covered = true
			}
		}
		if !covered {
			t.Errorf("the envbuilder container mounts %s (volume %s) read-only, and no ENVBUILDER_IGNORE_PATHS entry covers it: "+
				"envbuilder would try to move it before building, which an unprivileged container cannot do, and every start "+
				"would die with `temp remount: bind mount %s => /.envbuilder/mnt%s: permission denied`", path[1], name[1], path[1], path[1])
		}
	}
	if checked < 2 {
		t.Errorf("expected the credential and the helper among the read-only mounts, found %d", checked)
	}
}
