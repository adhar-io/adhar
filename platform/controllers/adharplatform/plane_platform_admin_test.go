package adharplatform

import (
	"encoding/json"
	"regexp"
	"strings"
	"testing"
)

// Plane's workspace, the API key the console acts through, and /god-mode/
// belong to the Keycloak platform admins. There is no local account: the
// break-glass plane-admin@adhar.local, which existed only because god-mode had
// no Keycloak sign-in, is gone (2026-12-26) — the fork's god-mode sign-in maps a
// verified Keycloak email to an existing instance admin.
//
// Guards, with comments stripped so the prose cannot satisfy them:
//   - the platform admins come from the keycloak-directory ConfigMap (named in
//     the Role, read-only), never a hardcoded user,
//   - an account is pre-created by email with no usable password, so the
//     fork's email lookup links the first Keycloak sign-in to it,
//   - the instance admins are exactly the platform admins, and only a directory
//     that names one changes them,
//   - the old console key is retired only after the Secret carries the new one,
//     and the Secret is stamped so plane-console-reload restarts the console.
func TestPlaneWorkspaceAndConsoleKeyBelongToThePlatformAdmin(t *testing.T) {
	const rel = "application/plane/manifests/instance-setup.yaml"
	body := readStackFile(t, rel)
	code := withoutComments(body)

	env, _ := containerEnv(t, body, "Job", "setup")
	dir := env["KEYCLOAK_DIRECTORY_CONFIGMAP"]
	if dir != "keycloak-directory" {
		t.Fatalf("KEYCLOAK_DIRECTORY_CONFIGMAP = %q; the keycloak package publishes the realm directory as keycloak-directory", dir)
	}
	granted := false
	role := stackObject(t, rel, "Role", "plane-instance-setup")
	for _, rule := range sliceOfMaps(role["rules"]) {
		if !listHas(toSlice(rule["resources"]), "configmaps") {
			continue
		}
		names, verbs := toSlice(rule["resourceNames"]), toSlice(rule["verbs"])
		if len(names) != 1 || toString(names[0]) != dir {
			t.Errorf("Role plane-instance-setup grants %v on ConfigMaps %v; it needs get on %q only", verbs, names, dir)
		}
		for _, v := range verbs {
			if toString(v) != "get" {
				t.Errorf("Role plane-instance-setup grants %s on ConfigMap %s; the script only reads it", toString(v), dir)
			}
		}
		granted = true
	}
	if !granted {
		t.Errorf("Role plane-instance-setup cannot read ConfigMap %s, where the platform admin is resolved from", dir)
	}

	for _, want := range []struct{ needle, why string }{
		{`f"{api}/configmaps/{name}"`, "the platform admin is read from the directory ConfigMap"},
		{`ADMIN_GROUP = "platform-admin"`, "the platform admin is the group KEYCLOAK_ADMIN_GROUPS maps to workspace admin"},
		{"u.set_unusable_password()", "the pre-created account has no password: Keycloak is its only way in"},
		{`last_login_medium="keycloak"`, "the pre-created account is a Keycloak account"},
		{"User.objects.filter(email=mail).first()", "an account that already signed in is reused, never duplicated"},
		{"InstanceAdmin.objects.get_or_create(instance=instance, user=u", "every platform admin is an instance admin"},
		{"InstanceAdmin.objects.filter(instance=instance).exclude(user__in=god)", "nobody outside the group stays an instance admin"},
		{"if god:\n", "instance admins change only when the directory named a platform admin"},
		{"token = APIToken.objects.create(user=key_user", "the console key is minted for the platform admin"},
		{`"adhar.io/token-created-at": minted`, "the Secret is stamped so a rotated key restarts the console"},
		{"owner = ws.owner", "a failed lookup keeps the current owner instead of migrating back"},
	} {
		if !strings.Contains(code, want.needle) {
			t.Errorf("plane instance-setup lacks %q: %s", want.needle, want.why)
		}
	}
	for _, gone := range []string{`"owner": user}`, "APIToken.objects.create(user=user", "local_admin", "set_password("} {
		if strings.Contains(code, gone) {
			t.Errorf("plane instance-setup still has a local admin or sets a password (%q)", gone)
		}
	}

	write := strings.Index(code, `kube("PATCH", f"{base}/{name}`)
	retire := strings.Index(code, ".exclude(pk=token.pk).update(is_active=False)")
	if retire < 0 {
		t.Error("plane instance-setup never deactivates the superseded console key")
	} else if write < 0 || retire < write {
		t.Error("plane instance-setup deactivates the old console key before the Secret carries the new one: a failed write would leave the console with a dead key")
	}

	reload := withoutComments(readStackFile(t, "application/plane/manifests/console-reload.yaml"))
	if !strings.Contains(reload, `{.metadata.annotations.adhar\.io/token-created-at}`) {
		t.Error("plane-console-reload compares only the Secret's creationTimestamp: a rotated key leaves it unchanged, so the console keeps the deactivated key")
	}
}

// No account in Plane has a password, and nothing in the platform holds one for
// it: the Password generator and the plane-admin-credentials Secret that `adhar
// get secrets -p plane` printed are gone. A cluster that still has the account
// hands what it owns to the platform admin and loses it — after the Secret
// carries the new console key, since the old key goes with the account — and
// deleting it never takes shared work: Django's own collector decides, and
// anything beyond the account's own rows leaves it deactivated instead.
// The REAL block is also run against Plane's models (see the README).
var adminPasswordGenerator = regexp.MustCompile(`kind: Password\s+(metadata:\s+)?name: plane-admin\s`)

func TestPlaneHasNoLocalAdminAccount(t *testing.T) {
	dir := "application/plane/"
	for _, name := range []string{"manifests/instance-setup.yaml", "manifests/project-access.yaml", "manifests/install.yaml",
		"manifests/sso.yaml", "manifests/secret-keys.yaml", "generate-manifests.sh"} {
		code := withoutComments(readStackFile(t, dir+name))
		for _, gone := range []string{"plane-admin-credentials", "ADMIN_PASSWORD"} {
			if strings.Contains(code, gone) {
				t.Errorf("%s still carries %q: the break-glass account's credential is back", name, gone)
			}
		}
		// The generator itself, or a generatorRef to it. (`plane-admin` alone is
		// also the god-mode frontend's container, so the name is matched as a
		// Password's.)
		if adminPasswordGenerator.MatchString(code) {
			t.Errorf("%s still declares or reads the Password generator plane-admin: the break-glass account's credential is back", name)
		}
	}

	body := readStackFile(t, dir+"manifests/instance-setup.yaml")
	code := withoutComments(body)
	env, _ := containerEnv(t, body, "Job", "setup")
	if env["RETIRED_LOCAL_ADMIN_EMAIL"] != "plane-admin@adhar.local" {
		t.Errorf("RETIRED_LOCAL_ADMIN_EMAIL = %q; clusters set up before 2026-12-26 hold plane-admin@adhar.local", env["RETIRED_LOCAL_ADMIN_EMAIL"])
	}
	for _, want := range []struct{ needle, why string }{
		{"rel.one_to_many or rel.one_to_one", "a foreign key to the user is one-to-many seen from it; many_to_one matches nothing and hands over nothing"},
		{"rel.on_delete is not models.CASCADE", "only what deleting the account would take needs handing over"},
		{"rows.update(**{field: heir})", "shared work is handed to the platform admin"},
		{"collector.collect([user])", "Django's own collector says what deleting the account would take"},
		{"if left:", "an account whose deletion would take shared work is deactivated, not deleted"},
		{"InstanceAdmin.objects.filter(user=old).delete()", "the retired account stops being an instance admin"},
		{"mail != RETIRED_EMAIL", "the directory can never make the retired account a platform admin"},
	} {
		if !strings.Contains(code, want.needle) {
			t.Errorf("plane instance-setup lacks %q: %s", want.needle, want.why)
		}
	}
	guard, del := strings.Index(code, "if left:"), strings.Index(code, "old.delete()")
	if del < 0 || guard < 0 || del < guard {
		t.Error("the retired account is deleted without first asking what its deletion would take")
	}
	write, retire := strings.Index(code, `kube("PATCH", f"{base}/{name}`), strings.Index(code, `print("retire: " + retire_local_account(`)
	if retire < 0 || write < 0 || retire < write {
		t.Error("the retired account is removed before the Secret carries the new console key; its old key goes with it")
	}

	// The god-mode sign-in comes back to Plane on its own path, which Keycloak must know.
	var client map[string]interface{}
	cm := stackObject(t, dir+"manifests/sso.yaml", "ConfigMap", "plane-app-keycloak-client")
	data, _ := cm["data"].(map[string]interface{})
	for _, v := range data {
		if json.Unmarshal([]byte(toString(v)), &client) == nil && client["clientId"] == "plane-app" {
			break
		}
	}
	found := false
	for _, u := range toSlice(client["redirectUris"]) {
		found = found || strings.HasSuffix(toString(u), "/api/instances/admins/keycloak/callback/")
	}
	if !found {
		t.Errorf("the plane-app client does not allow the god-mode callback (redirectUris %v); Keycloak refuses "+
			"every instance admin's sign-in with invalid_redirect_uri", client["redirectUris"])
	}
}
