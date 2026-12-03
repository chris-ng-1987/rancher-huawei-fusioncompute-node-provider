package main

import (
	"crypto/rand"
	"fmt"
	"math/big"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/rancher/machine/libmachine/drivers"
	"github.com/rancher/machine/libmachine/log"
	"github.com/rancher/machine/libmachine/ssh"
	gossh "golang.org/x/crypto/ssh"
)

// Random guest password generation for --fusioncompute-generate-password.
//
// FusionCompute's clone vmCustomization.password requires a concrete value;
// it does not generate one. When the operator asks the driver to generate a
// password we pick it here, send it as vmCustomization.password with
// isUpdateVmPassword=true (so FC resets the guest OS password on first boot),
// and persist it under the machine's store directory so it can be retrieved
// after provisioning. The value is never written to the logs.
const (
	generatedPasswordLength = 16
	generatedPasswordFile   = "fusioncompute-generated-password"

	// Character classes. Ambiguous glyphs (0/O, 1/l/I) and shell-hostile
	// characters (quotes, backslash, backtick, $, ;, &, |, <, >, parens,
	// whitespace) are excluded. Every class is represented at least once so
	// the result passes FusionCompute's Linux password complexity rules.
	passwordUpperChars  = "ABCDEFGHJKLMNPQRSTUVWXYZ"
	passwordLowerChars  = "abcdefghijkmnopqrstuvwxyz"
	passwordDigitChars  = "23456789"
	passwordSymbolChars = "!@#%^*-_=+"
	passwordAllChars    = passwordUpperChars + passwordLowerChars + passwordDigitChars + passwordSymbolChars
)

// randInt returns a cryptographically random int in [0, n).
func randInt(n int) (int, error) {
	if n <= 0 {
		return 0, fmt.Errorf("randInt: n must be positive, got %d", n)
	}
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0, err
	}
	return int(v.Int64()), nil
}

// generateRandomPassword returns a password of the requested length that
// contains at least one character from each class. It uses crypto/rand and a
// crypto/rand Fisher-Yates shuffle for the guaranteed classes.
func generateRandomPassword(length int) (string, error) {
	classes := []string{passwordUpperChars, passwordLowerChars, passwordDigitChars, passwordSymbolChars}
	if length < len(classes) {
		length = len(classes)
	}

	out := make([]byte, 0, length)
	for _, class := range classes {
		i, err := randInt(len(class))
		if err != nil {
			return "", err
		}
		out = append(out, class[i])
	}
	for len(out) < length {
		i, err := randInt(len(passwordAllChars))
		if err != nil {
			return "", err
		}
		out = append(out, passwordAllChars[i])
	}

	for i := len(out) - 1; i > 0; i-- {
		j, err := randInt(i + 1)
		if err != nil {
			return "", err
		}
		out[i], out[j] = out[j], out[i]
	}
	return string(out), nil
}

// ensureGeneratedPassword creates a random guest password when
// --fusioncompute-generate-password is set, or when
// --fusioncompute-set-vm-password is set with no password supplied. It forces
// the FusionCompute password-reset flags on. The generated value is stored
// (mode 0600) in the machine's store directory as
// "fusioncompute-generated-password" and is also kept on the driver so it
// persists in the machine's config state.
func (d *Driver) ensureGeneratedPassword() error {
	// Explicit flag, or the safety net: resetting the password without one
	// supplied would otherwise send an empty/blank password to FC.
	generate := d.GeneratePassword || (d.SetVMPassword && d.SSHPassword == "")
	if !generate {
		return nil
	}

	if d.GeneratePassword && d.SSHPassword != "" {
		log.Infof("FusionCompute: --fusioncompute-generate-password set; ignoring supplied --fusioncompute-ssh-password")
	}

	pw, err := generateRandomPassword(generatedPasswordLength)
	if err != nil {
		return fmt.Errorf("fusioncompute: generate random password: %w", err)
	}
	d.SSHPassword = pw
	d.SetVMPassword = true
	d.GeneratePassword = true

	path := generatedPasswordFile
	if d.BaseDriver != nil {
		path = d.ResolveStorePath(generatedPasswordFile)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("fusioncompute: create directory for generated password %s: %w", path, err)
	}
	if err := os.WriteFile(path, []byte(pw+"\n"), 0600); err != nil {
		return fmt.Errorf("fusioncompute: write generated password to %s: %w", path, err)
	}
	log.Infof("FusionCompute: generated a random guest password for %s (stored at %s)", d.VMName, path)
	return nil
}

// alignResetSSHUser forces the SSH user to root when the clone resets the
// guest password. FusionCompute's Linux customization always targets root
// (vmCustomization carries no username, and the changePassword action is not
// permitted for non-root users), so logging in as any other user with the new
// password would fail.
func (d *Driver) alignResetSSHUser() {
	if !d.SetVMPassword {
		return
	}
	current := d.GetSSHUsername()
	if current == "root" {
		return
	}
	log.Infof("FusionCompute: password reset targets root; overriding SSH user %q -> %q", current, "root")
	d.SSHUser = "root"
	if d.BaseDriver != nil {
		d.BaseDriver.SSHUser = "root"
	}
}

// Create is the heart of the driver. It performs the same workflow as
// the Ansible playbook the reference provisioning workflow:
//
//  1. authenticate against /service/session
//  2. verify the operator-supplied site URI
//  3. POST /vms/{template}/action/clone with cpu/memory/disk/NIC/IP
//  4. poll the returned task URI until progress==100 & status==success
//  5. capture the VM URN so later operations can find the host
//
// On success, GetIP() returns the guest IP discovered from FusionCompute and
// docker-machine can SSH in using the SSH key supplied via
// --fusioncompute-ssh-key-path
// (or the standard docker-machine --ssh-key-path / MACHINE_SSH_KEY_PATH).
// Password auth is not supported by libmachine v0.16.x; if the template
// does not contain a public key, pass --fusioncompute-ssh-password with
// --fusioncompute-set-vm-password so the VM's root password is set on
// first boot, then log in out-of-band to install the key.
func (d *Driver) Create() (err error) {
	if d.VMName == "" {
		d.VMName = d.BaseDriver.MachineName
	}
	log.Infof("FusionCompute: provisioning %q from template %q on %s", d.VMName, d.TemplateID, d.DCSHostname)

	if err := d.ensureSSHKey(); err != nil {
		return err
	}

	if err := d.ensureGeneratedPassword(); err != nil {
		return err
	}

	// FC's Linux guest customization resets the root account's password (the
	// clone API has no username field, and changePassword is not permitted for
	// non-root users). Keep the SSH user in sync so the key-install step — and
	// docker-machine's later logins — use the account whose password was set.
	d.alignResetSSHUser()

	c, err := d.newClient()
	if err != nil {
		return err
	}

	spec := d.buildCloneSpec()

	// Anti-affinity is applied at clone time through
	// vmConfig.properties.ruleIndex. Resolve (or create) the pool's rule
	// before the clone so every VM in the pool joins the same rule.
	if d.EnableAffinity {
		ruleIndex, ruleName, err := d.ensureAffinityRule(c)
		if err != nil {
			return err
		}
		spec.VMConfig.Properties.RuleIndex = ruleIndex
		log.Infof("FusionCompute: VM %q will join anti-affinity rule %q (index %d)", d.VMName, ruleName, ruleIndex)
	}

	log.Debugf("FusionCompute: POST clone request")
	task, err := c.CloneVM(d.TemplateID, spec)
	if err != nil {
		return fmt.Errorf("fusioncompute: clone request failed: %w", err)
	}
	log.Debugf("fusioncompute: clone spec was: name=%q description=%q", spec.Name, spec.Description)
	// FC's clone response carries two URIs:
	//   - task.URI      → new VM URN  (e.g. /service/sites/.../vms/i-000001B0)
	//   - task.TaskURI  → task tracker to poll for completion
	// The Ansible playbook reads these as `json.uri` and `json.taskUri`
	// respectively (the reference provisioning workflow).
	log.Infof("FusionCompute: clone task submitted: %s (vm=%s)", task.TaskURI, task.URI)

	// Poll the task URI until completion. We use task.TaskURI (NOT
	// task.URI, which is the VM URN and would never return progress).
	finished, err := c.WaitTask(task.TaskURI, 60, 15*time.Second)
	if err != nil {
		return fmt.Errorf("fusioncompute: clone task did not complete: %w", err)
	}
	if finished.Status != "success" {
		return fmt.Errorf("fusioncompute: clone task failed: %s (progress=%d)", finished.Status, finished.Progress)
	}

	// Prefer the VM URN returned alongside the task URI in the clone
	// response; fall back to a name-based lookup if FC didn't include
	// it (older builds).
	d.VMMoRef = task.URI
	if d.VMMoRef == "" {
		log.Debugf("FusionCompute: clone response did not include VM URI; querying by name")
		vm, err := c.findVMByName(d.VMName)
		if err != nil {
			return fmt.Errorf("fusioncompute: could not resolve new VM URN: %w", err)
		}
		d.VMMoRef = vm.URI
	}

	// The VM now exists. If any later step fails, delete it so a failed
	// create does not leave an orphan VM in FusionCompute. Opt out with
	// --fusioncompute-keep-failed-vm=true when you need to debug.
	if !d.KeepFailedVM {
		defer func() {
			if err != nil {
				log.Warnf("FusionCompute: provisioning failed (%v); deleting VM %s to avoid an orphan (set --fusioncompute-keep-failed-vm=true to keep it)", err, d.VMMoRef)
				if rmErr := d.Remove(); rmErr != nil {
					log.Warnf("FusionCompute: cleanup of VM %s failed: %v", d.VMMoRef, rmErr)
				}
			}
		}()
	}

	// Resolve the guest IP docker-machine will SSH to. The clone task does
	// not report the address the guest picks up at boot, so read it from the
	// VM's spec (GET {vmURI}) and poll until the guest has one.
	ip, err := d.waitForGuestIP(c, 40, 15*time.Second)
	if err != nil {
		return err
	}
	d.IPAddr = ip
	log.Infof("FusionCompute: VM %s cloned; guest IP is %s", d.VMMoRef, d.IPAddr)
	if err := d.waitForSSH(5*time.Minute, 5*time.Second); err != nil {
		return err
	}
	if err := d.installAuthorizedKey(c); err != nil {
		return err
	}
	if err := d.runCustomScript(); err != nil {
		return err
	}
	log.Infof("FusionCompute: driver Create() finished for %s; handing back to docker-machine/Rancher (Rancher's node init runs outside this driver)", d.VMName)
	return nil
}

// ensureSSHKey materializes the key pair docker-machine/Rancher will use.
//
// Precedence:
//
//  1. --fusioncompute-ssh-private-key: write the operator-supplied key to
//     the machine store and derive the matching public key. The key is used
//     for the initial login, so the template must already trust it.
//  2. --fusioncompute-ssh-key-path: use a pre-provisioned key. It must
//     exist; silently generating a different key at the operator's path
//     would produce a key the template does not trust.
//  3. neither: generate a key pair at libmachine's default
//     (<machine>/id_rsa). The password bootstrap installs its public key.
func (d *Driver) ensureSSHKey() error {
	if d.SSHPrivateKey != "" {
		return d.writeSSHPrivateKey()
	}

	if d.SSHKeyPath != "" {
		if _, err := os.Stat(d.SSHKeyPath); err != nil {
			if os.IsNotExist(err) {
				return fmt.Errorf("fusioncompute: SSH key %s does not exist; provision the key or use --fusioncompute-ssh-private-key", d.SSHKeyPath)
			}
			return fmt.Errorf("fusioncompute: stat SSH key %s: %w", d.SSHKeyPath, err)
		}
		return nil
	}

	path := ""
	if d.BaseDriver != nil {
		path = d.BaseDriver.GetSSHKeyPath()
		d.SSHKeyPath = path
		d.BaseDriver.SSHKeyPath = path
	}
	if path == "" {
		return fmt.Errorf("fusioncompute: no SSH key path")
	}
	if _, err := os.Stat(path); err == nil {
		return nil
	}
	log.Infof("FusionCompute: generating SSH keypair at %s", path)
	return ssh.GenerateSSHKey(path)
}

// writeSSHPrivateKey persists an operator-supplied private key in the
// machine store (mode 0600), derives its public key, and points
// BaseDriver.SSHKeyPath at it. The private key is cleared from the driver
// struct afterwards so it is not duplicated into the persisted machine
// config.
func (d *Driver) writeSSHPrivateKey() error {
	key := strings.TrimSpace(d.SSHPrivateKey)
	if key == "" {
		return fmt.Errorf("fusioncompute: --fusioncompute-ssh-private-key is empty")
	}

	// Parse before writing so an invalid key never replaces a working key.
	signer, err := gossh.ParsePrivateKey([]byte(key + "\n"))
	if err != nil {
		return fmt.Errorf("fusioncompute: parse SSH private key: %w (the key must be unencrypted; passphrase-protected keys are not supported)", err)
	}

	path := ""
	if d.BaseDriver != nil {
		path = d.BaseDriver.ResolveStorePath("id_rsa")
	}
	if path == "" {
		return fmt.Errorf("fusioncompute: no machine store path for the SSH key")
	}
	if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
		return fmt.Errorf("fusioncompute: create SSH key directory: %w", err)
	}
	if err := os.WriteFile(path, []byte(key+"\n"), 0600); err != nil {
		return fmt.Errorf("fusioncompute: write SSH private key: %w", err)
	}
	pub := gossh.MarshalAuthorizedKey(signer.PublicKey())
	if err := os.WriteFile(path+".pub", pub, 0644); err != nil {
		return fmt.Errorf("fusioncompute: write SSH public key: %w", err)
	}

	d.SSHKeyPath = path
	d.BaseDriver.SSHKeyPath = path
	d.SSHPrivateKey = ""
	log.Infof("FusionCompute: using the supplied SSH private key at %s", path)
	return nil
}

// waitForGuestIP polls the cloned VM's spec (GET {vmURI}) until
// FusionCompute reports a guest IP. The clone/provision task only tracks the
// clone itself and does not reflect the address the guest obtains on boot, so
// the IP is read from vmConfig.nics[0].ip (see VM.GuestIP).
func (d *Driver) waitForGuestIP(c *fcClient, attempts int, interval time.Duration) (string, error) {
	var last error
	for i := 0; i < attempts; i++ {
		vm, err := c.GetVM(d.VMMoRef)
		if err != nil {
			last = err
		} else if ip := vm.GuestIP(); ip != "" {
			return ip, nil
		} else {
			last = fmt.Errorf("guest IP empty")
		}
		time.Sleep(interval)
	}
	return "", fmt.Errorf("fusioncompute: no guest IP after clone: %w", last)
}

func (d *Driver) waitForSSH(timeout, interval time.Duration) error {
	addr := d.sshAddr()
	deadline := time.Now().Add(timeout)
	var last error

	// When no bootstrap password is configured, the key is the only way in.
	// Verify an authenticated handshake (not just TCP) so a template that
	// does not trust the key fails during Create instead of later during
	// Rancher's own node bootstrap.
	keyOnly := d.SSHPassword == ""
	var cfg *gossh.ClientConfig
	if keyOnly {
		// Reuse libmachine's native SSH config so key parsing and host-key
		// handling match the client Rancher itself will use.
		nativeCfg, err := ssh.NewNativeConfig(d.GetSSHUsername(), &ssh.Auth{Keys: []string{d.GetSSHKeyPath()}})
		if err != nil {
			return fmt.Errorf("fusioncompute: build SSH config for key auth: %w", err)
		}
		nativeCfg.Timeout = interval
		cfg = &nativeCfg
	}

	for time.Now().Before(deadline) {
		if keyOnly {
			client, err := gossh.Dial("tcp", addr, cfg)
			if err == nil {
				_ = client.Close()
				return nil
			}
			last = err
		} else {
			conn, err := net.DialTimeout("tcp", addr, interval)
			if err == nil {
				_ = conn.Close()
				return nil
			}
			last = err
		}
		time.Sleep(interval)
	}

	if keyOnly {
		return fmt.Errorf("fusioncompute: key-based SSH to %s as %q failed: %w (the template must already trust %s)", addr, d.GetSSHUsername(), last, d.publicSSHKeyPath())
	}
	return fmt.Errorf("fusioncompute: SSH %s not reachable: %w", addr, last)
}

// affinityRuleSettleDelay is how long the driver waits after creating a
// rule before reading the list back. Rancher can provision several machines
// of a pool concurrently; the delay lets concurrent rule creates become
// visible so every job converges on the same (lowest) ruleIndex. It is a
// variable so unit tests can remove the wait.
var affinityRuleSettleDelay = 2 * time.Second

// sanitizeRuleSegment keeps a cluster/pool identifier safe for a DRS rule
// name. Rancher names are already DNS-safe, but standalone users may pass a
// Rancher resource ID such as "fleet-default/my-cluster".
func sanitizeRuleSegment(segment string) string {
	segment = strings.TrimSpace(segment)
	segment = strings.Map(func(r rune) rune {
		if r == '/' || r == '\\' || r == ':' || unicode.IsSpace(r) {
			return '-'
		}
		return r
	}, segment)
	for strings.Contains(segment, "--") {
		segment = strings.ReplaceAll(segment, "--", "-")
	}
	return strings.Trim(segment, "-")
}

// affinityRuleName builds the stable, per-pool rule name requested by
// operators: rancher-<rancher-cluster-id>-<rancher-cluster-name>-<pool>.
// When the Rancher cluster id is not known yet (new clusters), the name is
// used for both segments and the duplicate segment is omitted:
// rancher-<rancher-cluster-name>-<pool>.
func affinityRuleName(clusterID, clusterName, poolName string) string {
	clusterID = sanitizeRuleSegment(clusterID)
	clusterName = sanitizeRuleSegment(clusterName)
	poolName = sanitizeRuleSegment(poolName)
	if clusterName == "" {
		clusterName = clusterID
	}
	if clusterID == "" {
		clusterID = clusterName
	}

	parts := []string{"rancher"}
	if clusterID != "" {
		parts = append(parts, clusterID)
	}
	if clusterName != "" && clusterName != clusterID {
		parts = append(parts, clusterName)
	}
	parts = append(parts, poolName)
	return strings.Join(parts, "-")
}

// legacyAffinityRuleName preserves the v0.3.0-beta.1 rule name
// (<fc-cluster-id>-<fc-cluster-name>-<pool>) for machine configs that do not
// have the Rancher cluster identity fields yet, so existing pools can keep
// scaling under the rule they already use.
func legacyAffinityRuleName(clusterID, clusterName, poolName string) string {
	clusterID = sanitizeRuleSegment(clusterID)
	clusterName = sanitizeRuleSegment(clusterName)
	poolName = sanitizeRuleSegment(poolName)
	if clusterName == "" {
		clusterName = clusterID
	}
	return strings.Join([]string{clusterID, clusterName, poolName}, "-")
}

// countRulesNamed reports how many rule groups share the exact name. More
// than one means concurrent creates won the race (or an operator created a
// duplicate manually); the driver still converges on the lowest index but
// logs the condition.
func countRulesNamed(groups []RuleGroup, ruleName string) int {
	count := 0
	for _, group := range groups {
		if group.RuleName == ruleName {
			count++
		}
	}
	return count
}

// ensureAffinityRule returns the ruleIndex of the pool's DRS anti-affinity
// rule, creating the rule only when the cluster's full rule list does not
// already contain it. The list is paginated (ListRuleGroups) so an existing
// rule is found even when it is not on the first page.
func (d *Driver) ensureAffinityRule(c *fcClient) (int, string, error) {
	clusterID, err := clusterIDFromLocation(d.Location)
	if err != nil {
		return 0, "", err
	}
	poolName := strings.TrimSpace(d.NodePoolName)
	if poolName == "" {
		return 0, "", fmt.Errorf("fusioncompute: affinity policy requires a node pool name")
	}

	clusterURI := strings.TrimRight(d.DCSSiteURI, "/") + "/clusters/" + clusterID
	rancherClusterID := strings.TrimSpace(d.RancherClusterID)
	rancherClusterName := strings.TrimSpace(d.RancherClusterName)

	var ruleName string
	if rancherClusterID == "" && rancherClusterName == "" {
		// v0.3.0-beta.1 machine configs predate the Rancher identity fields.
		// Keep their old FusionCompute-based rule name so new VMs join the
		// existing rule instead of splitting the pool across two rules.
		cluster, err := c.GetCluster(clusterURI)
		if err != nil {
			return 0, "", fmt.Errorf("fusioncompute: resolve cluster %s for legacy affinity rule: %w", clusterURI, err)
		}
		fcClusterName := strings.TrimSpace(cluster.Name)
		if fcClusterName == "" {
			fcClusterName = clusterID
		}
		ruleName = legacyAffinityRuleName(clusterID, fcClusterName, poolName)
		log.Warnf("FusionCompute: machine config has no Rancher cluster identity; using legacy anti-affinity rule %q. Edit and save the pool to adopt the rancher-<cluster>-<pool> naming.", ruleName)
	} else {
		ruleName = affinityRuleName(rancherClusterID, rancherClusterName, poolName)
	}

	groups, err := c.ListRuleGroups(clusterURI, drsRuleTypeAntiAffinity)
	if err != nil {
		return 0, "", fmt.Errorf("fusioncompute: list DRS rules for cluster %s: %w", clusterURI, err)
	}
	if index, ok := findRuleIndex(groups, ruleName); ok {
		if index <= 0 {
			return 0, ruleName, fmt.Errorf("fusioncompute: anti-affinity rule %q has invalid ruleIndex %d", ruleName, index)
		}
		if n := countRulesNamed(groups, ruleName); n > 1 {
			log.Warnf("FusionCompute: found %d anti-affinity rules named %q; using the lowest index %d", n, ruleName, index)
		}
		log.Infof("FusionCompute: reusing anti-affinity rule %q (index %d)", ruleName, index)
		return index, ruleName, nil
	}

	log.Infof("FusionCompute: creating anti-affinity rule %q", ruleName)
	if err := c.CreateDRSRule(clusterURI, ruleName); err != nil {
		// Another pool machine may have created the rule between our list
		// and our create. Treat an existing same-name rule as success.
		if groups, listErr := c.ListRuleGroups(clusterURI, drsRuleTypeAntiAffinity); listErr == nil {
			if index, ok := findRuleIndex(groups, ruleName); ok {
				if index <= 0 {
					return 0, ruleName, fmt.Errorf("fusioncompute: anti-affinity rule %q has invalid ruleIndex %d", ruleName, index)
				}
				if n := countRulesNamed(groups, ruleName); n > 1 {
					log.Warnf("FusionCompute: found %d anti-affinity rules named %q; using the lowest index %d", n, ruleName, index)
				}
				log.Infof("FusionCompute: reusing anti-affinity rule %q created concurrently (index %d)", ruleName, index)
				return index, ruleName, nil
			}
		}
		return 0, "", fmt.Errorf("fusioncompute: create DRS rule %q: %w", ruleName, err)
	}

	// The create response does not reliably include the new ruleIndex, so
	// re-read the rule list. Wait briefly first so other pool machines that
	// created the same rule concurrently are visible, then converge on the
	// lowest index.
	time.Sleep(affinityRuleSettleDelay)
	var lastErr error
	for attempt := 0; attempt < 5; attempt++ {
		groups, err := c.ListRuleGroups(clusterURI, drsRuleTypeAntiAffinity)
		if err == nil {
			if index, ok := findRuleIndex(groups, ruleName); ok {
				if index <= 0 {
					return 0, ruleName, fmt.Errorf("fusioncompute: anti-affinity rule %q has invalid ruleIndex %d", ruleName, index)
				}
				if n := countRulesNamed(groups, ruleName); n > 1 {
					log.Warnf("FusionCompute: found %d anti-affinity rules named %q; using the lowest index %d", n, ruleName, index)
				}
				log.Infof("FusionCompute: anti-affinity rule %q has index %d", ruleName, index)
				return index, ruleName, nil
			}
		} else {
			lastErr = err
		}
		time.Sleep(2 * time.Second)
	}
	if lastErr != nil {
		return 0, "", fmt.Errorf("fusioncompute: read back DRS rule %q: %w", ruleName, lastErr)
	}
	return 0, "", fmt.Errorf("fusioncompute: DRS rule %q was created but did not appear in the rule list", ruleName)
}

// buildCloneSpec translates our driver fields into the JSON body the
// FusionCompute clone endpoint expects. The struct is defined in
// client.go and is deliberately close to the playbook's server_spec.
//
// We intentionally populate every field the playbook sets, including
// those whose value is the empty string / null, so the JSON shape
// matches what FC's schema validator accepts.
//
// VMName fall-back: docker-machine only guarantees that
// BaseDriver.MachineName is populated (that's the positional argument
// to `docker-machine create <name>`). Our optional
// `fusioncompute-vm-description` flag does NOT cover VMName, and
// `NewDriver` is not always invoked on the plugin server's path.
// Fall back to MachineName when VMName is empty so the cloned VM
// always has a non-empty name (FC rejects "" with 10000001).
func (d *Driver) buildCloneSpec() *CloneSpec {
	vmName := d.VMName
	if vmName == "" {
		vmName = d.BaseDriver.MachineName
	}
	description := strings.TrimSpace(d.VMDescription)
	if description == "" {
		description = defaultVMDescription
	}
	spec := &CloneSpec{
		Name:          vmName,
		Description:   description,
		Group:         "",
		IsBindingHost: "false",
		Location:      d.Location,
		AutoBoot:      true,
	}
	// Group is always set to "" to match the playbook's `group: ""`.
	// FC's schema validator accepts this on the build our playbook
	// was authored against (the only known good body).

	// Properties: the playbook always sends three explicit null
	// sub-fields (bootOptions, isEnableHa, vmFaultProcess). The FC
	// schema validator expects `properties` to be present with all
	// three nulls; omitting it was the previous errorCode 10000001
	// cause. We allocate the struct with all-nil interface{} fields
	// so it marshals to {"bootOptions":null,"isEnableHa":null,"vmFaultProcess":null}.
	spec.VMConfig.Properties.BootOptions = nil
	spec.VMConfig.Properties.IsEnableHA = nil
	spec.VMConfig.Properties.VMFaultProcess = nil

	spec.VMConfig.CPU.Quantity = strconv.Itoa(d.CPUCount)
	spec.VMConfig.CPU.CoresPerSocket = 1
	spec.VMConfig.CPU.Reservation = 0
	spec.VMConfig.CPU.Weight = "1000"
	spec.VMConfig.CPU.Limit = 0
	spec.VMConfig.CPU.CPUHotPlug = 1
	spec.VMConfig.CPU.CPUPolicy = "shared"
	spec.VMConfig.CPU.CPUThreadPolicy = "prefer"

	memMB := d.MemoryMB
	spec.VMConfig.Memory.QuantityMB = strconv.Itoa(memMB)
	spec.VMConfig.Memory.Reservation = 0
	spec.VMConfig.Memory.Weight = strconv.Itoa(memMB * 10)
	spec.VMConfig.Memory.HugePage = "4K"
	spec.VMConfig.Memory.Limit = 0
	spec.VMConfig.Memory.MemHotPlug = 1

	// Single boot disk — same shape as the playbook's `disks:` block.
	disk := struct {
		DatastoreURN    string `json:"datastoreUrn"`
		QuantityGB      int    `json:"quantityGB"`
		SequenceNum     int    `json:"sequenceNum"`
		Type            string `json:"type"`
		IndepDisk       bool   `json:"indepDisk"`
		PersistentDisk  bool   `json:"persistentDisk"`
		IsThin          bool   `json:"isThin"`
		VolType         int    `json:"volType"`
		PCIType         string `json:"pciType"`
		BootOrder       int    `json:"bootOrder"`
		Encrypted       string `json:"encrypted"`
		StorageProtocol string `json:"storageProtocol"`
	}{
		DatastoreURN:    d.DatastoreURN,
		QuantityGB:      d.DiskGB,
		SequenceNum:     1,
		Type:            "normal",
		IndepDisk:       false,
		PersistentDisk:  true,
		IsThin:          true,
		VolType:         0,
		PCIType:         "VIRTIO",
		BootOrder:       1,
		Encrypted:       "0",
		StorageProtocol: "0",
	}
	spec.VMConfig.Disks = append(spec.VMConfig.Disks, disk)

	nic := struct {
		Name             string `json:"name"`
		PortGroupURN     string `json:"portGroupUrn"`
		SequenceNum      int    `json:"sequenceNum"`
		VirtIO           int    `json:"virtIo"`
		BootOrder        int    `json:"bootOrder"`
		ConnectAtPowerOn bool   `json:"connectAtPowerOn"`
	}{
		Name:             "Network Adapter 0",
		PortGroupURN:     d.PortGroupURN,
		SequenceNum:      0,
		VirtIO:           1,
		BootOrder:        3,
		ConnectAtPowerOn: true,
	}
	spec.VMConfig.NICs = append(spec.VMConfig.NICs, nic)

	spec.VMCustomization.OSType = "Linux"
	spec.VMCustomization.UpdatePassword = d.SetVMPassword
	// vmcustomizationId: playbook sends null. We mirror that exactly;
	// an empty string here is rejected by FC with errorCode 10000001.
	spec.VMCustomization.VMCustomizationID = nil
	spec.VMCustomization.Hostname = vmName // same fall-back as spec.Name

	// Password handling:
	//   - By default (matches the Ansible playbook), password="" and
	//     isUpdateVmPassword=false so FC keeps the template's root
	//     password and does not reset it on first boot.
	//   - When the user supplies --fusioncompute-ssh-password together
	//     with --fusioncompute-set-vm-password, we send the password
	//     and flip isUpdateVmPassword=true so FC actually resets the
	//     cloned VM's root account on first boot. This is a recovery
	//     path for templates that don't have a baked-in public key —
	//     the operator can SSH in with the password, install the key,
	//     and then docker-machine can use key-based auth.
	// FC's schema validator requires that isUpdateVmPassword and the
	// password value be sent as the matching pair; we therefore always
	// send both fields and only the values change.
	spec.VMCustomization.Password = d.SSHPassword
	spec.VMCustomization.IsUpdateVMPassword = d.SetVMPassword

	// NIC addressing: DHCP. Send a bare `{ipVersion,sequenceNum}` entry so
	// the guest obtains its address at boot. The slice must be non-empty:
	// FC rejects an empty/absent nicSpecification on this build.
	spec.VMCustomization.NICSpecification = []NICSpecification{{
		IPVersion:   4,
		SequenceNum: 1,
	}}

	return spec
}

// findVMByName is a small helper for the post-clone name -> URN lookup.
func (c *fcClient) findVMByName(name string) (*VM, error) {
	if err := c.ensureSite(); err != nil {
		return nil, err
	}
	// Many FusionCompute versions support a filter; fall back to listing.
	var resp struct {
		Vms []VM `json:"vms"`
	}
	if err := c.doJSON(http.MethodGet, c.siteURI+"/vms?filter=name eq "+name, nil, &resp); err != nil {
		return nil, err
	}
	for i := range resp.Vms {
		if resp.Vms[i].Name == name {
			return &resp.Vms[i], nil
		}
	}
	return nil, fmt.Errorf("no VM named %q in site %s", name, c.siteURI)
}

// pollURI picks the right URI to poll from a Task response. FC's
// clone endpoint returns both `uri` (the new VM URN) and `taskUri`
// (the task tracker); action endpoints (start/stop/delete) return
// only `uri`, which IS the task tracker on those endpoints. This
// helper picks `taskUri` if present, falling back to `uri`.
func pollURI(t *Task) string {
	if t.TaskURI != "" {
		return t.TaskURI
	}
	return t.URI
}

// Remove stops (if running) and deletes the VM.
func (d *Driver) Remove() error {
	// Machines created by v0.2.0-beta.4 or earlier were provisioned with
	// certificate verification disabled and their saved config has no
	// skipTlsVerify value. Keep that trust model for removal so upgrading
	// the driver does not make old machines impossible to delete; new
	// machines persist the effective setting and are unaffected.
	skipTLSVerify := d.SkipTLSVerify
	if d.legacySkipTLSVerify && !skipTLSVerify {
		skipTLSVerify = true
		log.Warnf("FusionCompute: machine %s was created before skipTlsVerify was persisted; skipping VRM TLS verification for removal, matching the driver that provisioned it", d.MachineName)
	}
	c, err := d.newClientWithSkipTLSVerify(skipTLSVerify)
	if err != nil {
		return err
	}
	if d.VMMoRef == "" {
		name := d.VMName
		if name == "" && d.BaseDriver != nil {
			name = d.BaseDriver.MachineName
		}
		if name != "" {
			if vm, err := c.findVMByName(name); err == nil {
				d.VMMoRef = vm.URI
			}
		}
	}
	if d.VMMoRef == "" {
		return nil
	}

	if t, err := c.PowerAction(d.VMMoRef, "forceStop"); err == nil {
		_, _ = c.WaitTask(pollURI(t), 12, 5*time.Second)
	}

	if err := c.DeleteVM(d.VMMoRef); err != nil {
		if strings.Contains(err.Error(), "status=404") {
			d.VMMoRef = ""
			return nil
		}
		return fmt.Errorf("fusioncompute: delete failed: %w", err)
	}
	d.VMMoRef = ""
	return nil
}

// Start powers the VM on.
func (d *Driver) Start() error {
	c, err := d.newClient()
	if err != nil {
		return err
	}
	t, err := c.PowerAction(d.VMMoRef, "start")
	if err != nil {
		return err
	}
	_, err = c.WaitTask(pollURI(t), 30, 5*time.Second)
	return err
}

// Stop performs a graceful guest shutdown.
func (d *Driver) Stop() error {
	c, err := d.newClient()
	if err != nil {
		return err
	}
	t, err := c.PowerAction(d.VMMoRef, "stop")
	if err != nil {
		return err
	}
	_, err = c.WaitTask(pollURI(t), 30, 5*time.Second)
	return err
}

// Restart combines Stop + Start. Some FusionCompute versions also expose
// a native "reboot" action; we use the explicit pair for portability.
func (d *Driver) Restart() error {
	if err := d.Stop(); err != nil {
		return err
	}
	return d.Start()
}

// Kill is an unconditional hard power-off.
func (d *Driver) Kill() error {
	c, err := d.newClient()
	if err != nil {
		return err
	}
	t, err := c.PowerAction(d.VMMoRef, "forceStop")
	if err != nil {
		return err
	}
	_, err = c.WaitTask(pollURI(t), 30, 5*time.Second)
	return err
}

// GetURL is unused for IaaS drivers but docker-machine's interface requires it.
func (d *Driver) GetURL() (string, error) {
	ip, err := d.GetIP()
	if err != nil {
		return "", err
	}
	return fmt.Sprintf("tcp://%s", net.JoinHostPort(ip, "2376")), nil
}

// GetSSHKeyPath returns the SSH private key path. The driver reads
// this from --fusioncompute-ssh-key-path (env FUSIONCOMPUTE_SSH_KEY_PATH)
// in SetConfigFromFlags; when unset it returns "" and libmachine falls
// back to its standard --ssh-key-path / MACHINE_SSH_KEY_PATH lookup.
//
// Note: the standard docker-machine --ssh-key-path flag is *not* a
// built-in global flag in v0.16.x (libmachine/drivers/rpc/server.go
// only forwards flags declared by GetCreateFlags()), so users must
// pass --fusioncompute-ssh-key-path or set FUSIONCOMPUTE_SSH_KEY_PATH.
func (d *Driver) GetSSHKeyPath() string {
	if d.SSHKeyPath != "" {
		return d.SSHKeyPath
	}
	if d.BaseDriver != nil {
		return d.BaseDriver.GetSSHKeyPath()
	}
	return ""
}

func (d *Driver) publicSSHKeyPath() string {
	return d.GetSSHKeyPath() + ".pub"
}

func (d *Driver) sshAddr() string {
	port := d.SSHPort
	if port == 0 {
		port = 22
	}
	return net.JoinHostPort(d.IPAddr, strconv.Itoa(port))
}

// keyInstallTimeout bounds how long we wait for the guest's SSH password auth
// to accept the reset password. FusionCompute customization can lag sshd
// coming up (and the guest IP can change), so this is generous.
const keyInstallTimeout = 10 * time.Minute

func (d *Driver) installAuthorizedKey(c *fcClient) error {
	if d.SSHPassword == "" {
		log.Infof("FusionCompute: no bootstrap password set; skipping key install (template must already trust %s)", d.publicSSHKeyPath())
		return nil
	}
	pub, err := os.ReadFile(d.publicSSHKeyPath())
	if err != nil {
		return fmt.Errorf("fusioncompute: read public key: %w", err)
	}
	key := strings.TrimSpace(string(pub))
	user := d.GetSSHUsername()
	log.Infof("FusionCompute: installing SSH key for user %q via password login (password length %d) at %s", user, len(d.SSHPassword), d.sshAddr())
	cfg := &gossh.ClientConfig{
		User:            user,
		Auth:            []gossh.AuthMethod{gossh.Password(d.SSHPassword)},
		HostKeyCallback: gossh.InsecureIgnoreHostKey(),
		Timeout:         20 * time.Second,
	}

	deadline := time.Now().Add(keyInstallTimeout)
	var last error
	attempt := 0
	lastLog := time.Time{}
	for time.Now().Before(deadline) {
		attempt++

		// FC can report an address before the guest has settled, and the
		// DHCP lease can change while customization runs. Re-resolve on
		// every attempt so we follow the VM's current address instead of
		// pinning a stale one for the whole window.
		d.refreshGuestIP(c)

		client, err := gossh.Dial("tcp", d.sshAddr(), cfg)
		if err != nil {
			last = err
			if attempt == 1 || time.Since(lastLog) >= 60*time.Second {
				log.Infof("FusionCompute: waiting for password SSH on %s for %q (attempt %d): %v", d.sshAddr(), user, attempt, err)
				lastLog = time.Now()
			}
			time.Sleep(5 * time.Second)
			continue
		}
		session, err := client.NewSession()
		if err != nil {
			_ = client.Close()
			return err
		}
		cmd := "mkdir -p ~/.ssh && chmod 700 ~/.ssh && umask 077 && grep -qxF " + strconv.Quote(key) + " ~/.ssh/authorized_keys 2>/dev/null || echo " + strconv.Quote(key) + " >> ~/.ssh/authorized_keys"
		err = session.Run(cmd)
		_ = session.Close()
		_ = client.Close()
		if err != nil {
			return fmt.Errorf("fusioncompute: install authorized_keys: %w", err)
		}
		log.Infof("FusionCompute: installed SSH public key for user %s", user)
		return nil
	}
	return fmt.Errorf("fusioncompute: password SSH for key install failed for user %q at %s: %w (verify the guest password; if it is valid, ensure --fusioncompute-ssh-user matches the account FusionCompute resets, normally root)", user, d.sshAddr(), last)
}

// refreshGuestIP re-reads the VM from FusionCompute and updates d.IPAddr when
// FC reports a different, usable guest address. Best-effort: errors leave the
// current address untouched.
func (d *Driver) refreshGuestIP(c *fcClient) {
	if c == nil || d.VMMoRef == "" {
		return
	}
	vm, err := c.GetVM(d.VMMoRef)
	if err != nil || vm == nil {
		return
	}
	ip := vm.GuestIP()
	if ip == "" || ip == d.IPAddr {
		return
	}
	log.Infof("FusionCompute: guest IP for %s changed %s -> %s", d.VMName, d.IPAddr, ip)
	d.IPAddr = ip
}

// drivers.Driver interface compliance check at compile time.
var _ drivers.Driver = (*Driver)(nil)
