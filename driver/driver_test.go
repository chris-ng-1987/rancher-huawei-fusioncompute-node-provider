package main

import (
	"encoding/json"
	"encoding/pem"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/rancher/machine/libmachine/drivers"
	"github.com/rancher/machine/libmachine/mcnflag"
	libssh "github.com/rancher/machine/libmachine/ssh"
	"github.com/rancher/machine/libmachine/state"
)

// TestBuildCloneSpec asserts that buildCloneSpec() populates the JSON
// payload with the values we set on the Driver. This is a pure unit test
// so it can run without a live FusionCompute host.
func TestBuildCloneSpec(t *testing.T) {
	d := &Driver{
		VMName:        "test-vm-01",
		VMDescription: "unit test",
		CPUCount:      4,
		MemoryMB:      8192,
		DiskGB:        100,
		PortGroupURN:  "urn:test:pg",
		DatastoreURN:  "urn:test:ds",
	}

	spec := d.buildCloneSpec()

	if spec.Name != "test-vm-01" {
		t.Errorf("expected Name=test-vm-01, got %q", spec.Name)
	}
	// cpu/memory numerics must be marshaled as JSON strings — the
	// Ansible playbook's `to_json` filter produces strings for
	// templated values, and FC's schema validator accepts (in fact
	// appears to require) the string form on this build.
	if spec.VMConfig.CPU.Quantity != "4" {
		t.Errorf("expected CPU.Quantity=\"4\" (string), got %q", spec.VMConfig.CPU.Quantity)
	}
	if spec.VMConfig.Memory.QuantityMB != "8192" {
		t.Errorf("expected Memory.QuantityMB=\"8192\" (string), got %q", spec.VMConfig.Memory.QuantityMB)
	}
	if spec.VMConfig.Memory.Weight != "81920" {
		t.Errorf("expected Memory.Weight=\"81920\" (string), got %q", spec.VMConfig.Memory.Weight)
	}
	if len(spec.VMConfig.Disks) != 1 {
		t.Fatalf("expected 1 disk, got %d", len(spec.VMConfig.Disks))
	}
	if spec.VMConfig.Disks[0].QuantityGB != 100 {
		t.Errorf("expected disk size 100 GB, got %d", spec.VMConfig.Disks[0].QuantityGB)
	}
	if spec.VMConfig.Disks[0].DatastoreURN != "urn:test:ds" {
		t.Errorf("expected datastore URN urn:test:ds, got %q", spec.VMConfig.Disks[0].DatastoreURN)
	}
	if len(spec.VMConfig.NICs) != 1 {
		t.Fatalf("expected 1 NIC, got %d", len(spec.VMConfig.NICs))
	}
	if spec.VMConfig.NICs[0].PortGroupURN != "urn:test:pg" {
		t.Errorf("expected NIC port-group urn:test:pg, got %q", spec.VMConfig.NICs[0].PortGroupURN)
	}
	if spec.VMCustomization.Hostname != "test-vm-01" {
		t.Errorf("expected customization hostname=test-vm-01, got %q", spec.VMCustomization.Hostname)
	}
	if spec.VMCustomization.OSType != "Linux" {
		t.Errorf("expected osType=Linux, got %q", spec.VMCustomization.OSType)
	}
	// vmcustomizationId must be JSON null — FC rejects "" with
	// errorCode 10000001 ("请求消息格式非法").
	if spec.VMCustomization.VMCustomizationID != nil {
		t.Errorf("expected vmcustomizationId=nil, got %#v", spec.VMCustomization.VMCustomizationID)
	}
	// vmConfig.properties is REQUIRED and must carry three explicit
	// null sub-fields, exactly like the working playbook body. The
	// previous (omitted-pointer) approach was rejected by FC's
	// schema validator.
	if spec.VMConfig.Properties.BootOptions != nil ||
		spec.VMConfig.Properties.IsEnableHA != nil ||
		spec.VMConfig.Properties.VMFaultProcess != nil {
		t.Errorf("expected properties.{bootOptions,isEnableHa,vmFaultProcess}=nil, got %+v", spec.VMConfig.Properties)
	}
	// group is always set to "" — mirrors the working playbook.
	if spec.Group != "" {
		t.Errorf("expected group=\"\", got %q", spec.Group)
	}
	// Password is always set to "" — the reference body always sends the
	// field, empty when no reset is requested. With IsUpdateVmPassword=false
	// FC does NOT reset the root account — the new VM keeps the
	// template's baked-in root password.
	if spec.VMCustomization.Password != "" {
		t.Errorf("expected empty customization password, got %q", spec.VMCustomization.Password)
	}
	if spec.VMCustomization.IsUpdateVMPassword {
		t.Errorf("expected IsUpdateVmPassword=false so the empty password is a no-op (do NOT update)")
	}
	if len(spec.VMCustomization.NICSpecification) != 1 {
		t.Fatalf("expected 1 nicSpecification, got %d", len(spec.VMCustomization.NICSpecification))
	}
	ns := spec.VMCustomization.NICSpecification[0]
	if ns.IPVersion != 4 || ns.SequenceNum != 1 {
		t.Errorf("NIC spec must be {ipVersion:4, sequenceNum:1}, got %+v", ns)
	}
}

// TestBuildCloneSpecDHCP verifies the clone spec always produces a single
// bare nicSpecification entry `{ipVersion:4, sequenceNum:1}` so the guest
// obtains its address via DHCP. FC rejects an empty/absent nicSpecification
// on this build, so DHCP must still send one entry rather than `[]`.
func TestBuildCloneSpecDHCP(t *testing.T) {
	d := &Driver{
		VMName:       "dhcp-vm-01",
		CPUCount:     2,
		MemoryMB:     4096,
		DiskGB:       100,
		PortGroupURN: "urn:test:pg",
		DatastoreURN: "urn:test:ds",
	}

	spec := d.buildCloneSpec()

	if len(spec.VMCustomization.NICSpecification) != 1 {
		t.Fatalf("expected 1 nicSpecification entry for DHCP, got %d", len(spec.VMCustomization.NICSpecification))
	}
	ns := spec.VMCustomization.NICSpecification[0]
	if ns.IPVersion != 4 || ns.SequenceNum != 1 {
		t.Errorf("DHCP NIC spec must be {ipVersion:4, sequenceNum:1}, got %+v", ns)
	}

	buf, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(buf)

	if !strings.Contains(s, `"nicSpecification":[{"ipVersion":4,"sequenceNum":1}]`) {
		t.Errorf(`DHCP payload must contain "nicSpecification":[{"ipVersion":4,"sequenceNum":1}], got: %s`, s)
	}
	if strings.Contains(s, `"nicSpecification":null`) {
		t.Errorf(`DHCP payload must not send "nicSpecification":null, got: %s`, s)
	}
	if strings.Contains(s, `"nicSpecification":[]`) {
		t.Errorf(`DHCP payload must not send an empty "nicSpecification":[], got: %s`, s)
	}
}

// TestVMGuestIP verifies the DHCP address is read from
// vmConfig.nics[0].ip — FC's GET {vmURI} response has no usable top-level
// `ip` on this build, so the NIC spec is the source of truth.
func TestVMGuestIP(t *testing.T) {
	body := []byte(`{
		"uri": "/service/sites/1/vms/i-000001E2",
		"name": "test-vm-01",
		"status": "running",
		"ip": "",
		"vmConfig": {
			"nics": [
				{"name": "Network Adapter 0", "ip": "192.0.2.10", "sequenceNum": 0}
			]
		}
	}`)
	var vm VM
	if err := json.Unmarshal(body, &vm); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if got := vm.GuestIP(); got != "192.0.2.10" {
		t.Errorf("GuestIP()=%q, want 192.0.2.10", got)
	}

	// Prefer the primary NIC even if a secondary one is listed first.
	mixed := []byte(`{"vmConfig":{"nics":[{"ip":"10.0.0.2","sequenceNum":1},{"ip":"10.0.0.3","sequenceNum":0}]}}`)
	var vm2 VM
	if err := json.Unmarshal(mixed, &vm2); err != nil {
		t.Fatalf("unmarshal mixed: %v", err)
	}
	if got := vm2.GuestIP(); got != "10.0.0.3" {
		t.Errorf("GuestIP()=%q, want primary NIC 10.0.0.3", got)
	}

	// No address yet (guest still booting) -> "".
	empty := []byte(`{"vmConfig":{"nics":[{"ip":"","sequenceNum":0}]}}`)
	var vm3 VM
	if err := json.Unmarshal(empty, &vm3); err != nil {
		t.Fatalf("unmarshal empty: %v", err)
	}
	if got := vm3.GuestIP(); got != "" {
		t.Errorf("GuestIP()=%q, want empty", got)
	}

	// FC reports 0.0.0.0 until DHCP has assigned an address; that must not
	// be accepted as the guest IP (otherwise SSH dials 0.0.0.0).
	zero := []byte(`{"vmConfig":{"nics":[{"ip":"0.0.0.0","sequenceNum":0}]}}`)
	var vm4 VM
	if err := json.Unmarshal(zero, &vm4); err != nil {
		t.Fatalf("unmarshal zero: %v", err)
	}
	if got := vm4.GuestIP(); got != "" {
		t.Errorf("GuestIP()=%q, want empty for the 0.0.0.0 placeholder", got)
	}

	// Skip a 0.0.0.0 primary NIC in favour of a NIC that does have an address.
	zeroThenReal := []byte(`{"vmConfig":{"nics":[{"ip":"0.0.0.0","sequenceNum":0},{"ip":"10.0.0.9","sequenceNum":1}]}}`)
	var vm5 VM
	if err := json.Unmarshal(zeroThenReal, &vm5); err != nil {
		t.Fatalf("unmarshal zeroThenReal: %v", err)
	}
	if got := vm5.GuestIP(); got != "10.0.0.9" {
		t.Errorf("GuestIP()=%q, want 10.0.0.9 (0.0.0.0 primary skipped)", got)
	}
}

// TestValidate exercises the required-field check without making API calls.
func TestValidate(t *testing.T) {
	d := &Driver{}
	if err := d.validate(); err == nil {
		t.Fatal("expected validation error on empty driver, got nil")
	}

	d.DCSHostname = "dcs.example.com"
	d.DCSUsername = "admin"
	d.DCSPassword = "secret"
	d.DCSSiteURI = "/service/sites/1"
	d.TemplateID = "tpl"
	d.PortGroupURN = "urn:pg"
	d.DatastoreURN = "urn:ds"
	if err := d.validate(); err != nil {
		t.Fatalf("expected validation to pass with required fields set, got %v", err)
	}
}

// TestValidateSiteURI verifies the site URI is required and must be a
// canonical /service/sites/<id> path.
func TestValidateSiteURI(t *testing.T) {
	base := func() *Driver {
		return &Driver{
			DCSHostname:  "dcs.example.com",
			DCSUsername:  "admin",
			DCSPassword:  "secret",
			TemplateID:   "tpl",
			PortGroupURN: "urn:pg",
			DatastoreURN: "urn:ds",
		}
	}

	if err := base().validate(); err == nil {
		t.Fatal("expected an error when the site URI is missing")
	}

	for _, uri := range []string{
		"/sites/1",
		"service/sites/1",
		"/service/sites/",
		"/service/sites/1/extra",
		"https://vrm.example.com/service/sites/1",
	} {
		d := base()
		d.DCSSiteURI = uri
		if err := d.validate(); err == nil {
			t.Errorf("expected %q to be rejected", uri)
		}
	}

	d := base()
	d.DCSSiteURI = "/service/sites/1"
	if err := d.validate(); err != nil {
		t.Fatalf("expected a canonical site URI to pass, got %v", err)
	}
}

// TestNormalizeSiteURI covers the accepted operator input forms.
func TestNormalizeSiteURI(t *testing.T) {
	cases := map[string]string{
		"/service/sites/1":            "/service/sites/1",
		"/service/sites/1/":           "/service/sites/1",
		"/sites/1":                    "/service/sites/1",
		"sites/1":                     "/service/sites/1",
		"service/sites/1":             "/service/sites/1",
		"1":                           "/service/sites/1",
		"  /service/sites/1/  ":       "/service/sites/1",
		"":                            "",
		"/":                           "",
		"/service/sites/":             "",
		"/service/sites/1/extra":      "",
		"https://vrm/service/sites/1": "",
	}

	for input, want := range cases {
		if got := normalizeSiteURI(input); got != want {
			t.Errorf("normalizeSiteURI(%q) = %q, want %q", input, got, want)
		}
	}
}

// TestSetConfigFromFlagsSiteURINormalization verifies the driver canonicalizes
// a short site path before validation.
func TestSetConfigFromFlagsSiteURINormalization(t *testing.T) {
	d := NewDriver("n", "/tmp")
	opts := fakeDriverOptions{
		"fusioncompute-dcs-hostname":   "dcs.example.com",
		"fusioncompute-dcs-username":   "admin",
		"fusioncompute-dcs-password":   "secret",
		"fusioncompute-dcs-site-uri":   "/sites/1",
		"fusioncompute-template-id":    "tpl",
		"fusioncompute-port-group-urn": "urn:pg",
		"fusioncompute-datastore-urn":  "urn:ds",
	}

	if err := d.SetConfigFromFlags(opts); err != nil {
		t.Fatalf("SetConfigFromFlags: %v", err)
	}
	if d.DCSSiteURI != "/service/sites/1" {
		t.Fatalf("DCSSiteURI = %q, want %q", d.DCSSiteURI, "/service/sites/1")
	}
}

// TestEnsureSiteRequiresURI verifies the client does not auto-discover sites.
func TestEnsureSiteRequiresURI(t *testing.T) {
	c := &fcClient{}
	if err := c.ensureSite(); err == nil {
		t.Fatal("expected an error with an empty site URI")
	}

	c.siteURI = "/service/sites/1"
	if err := c.ensureSite(); err != nil {
		t.Fatalf("expected a supplied site URI to pass, got %v", err)
	}
}

// TestValidateSSHAuthModes verifies that the private-key mode is accepted on
// its own and rejected when combined with the password/recovery or key-path
// modes.
func TestValidateSSHAuthModes(t *testing.T) {
	base := func() *Driver {
		return &Driver{
			DCSHostname:  "dcs.example.com",
			DCSUsername:  "admin",
			DCSPassword:  "secret",
			DCSSiteURI:   "/service/sites/1",
			TemplateID:   "tpl",
			PortGroupURN: "urn:pg",
			DatastoreURN: "urn:ds",
		}
	}

	keyOnly := base()
	keyOnly.SSHPrivateKey = "key"
	if err := keyOnly.validate(); err != nil {
		t.Fatalf("private key alone should validate, got %v", err)
	}

	for name, mutate := range map[string]func(*Driver){
		"key path":          func(d *Driver) { d.SSHKeyPath = "/tmp/id_rsa" },
		"password":          func(d *Driver) { d.SSHPassword = "secret" },
		"set vm password":   func(d *Driver) { d.SetVMPassword = true },
		"generate password": func(d *Driver) { d.GeneratePassword = true },
	} {
		d := base()
		d.SSHPrivateKey = "key"
		mutate(d)
		if err := d.validate(); err == nil {
			t.Errorf("%s combined with private key should be rejected", name)
		}
	}
}

// TestBuildCloneSpecKeyOnly verifies that key-only provisioning never sends a
// guest password or requests a password reset from FusionCompute.
func TestBuildCloneSpecKeyOnly(t *testing.T) {
	d := &Driver{
		VMName:        "key-only",
		CPUCount:      2,
		MemoryMB:      4096,
		DiskGB:        100,
		PortGroupURN:  "urn:pg",
		DatastoreURN:  "urn:ds",
		SSHPrivateKey: "key",
	}

	spec := d.buildCloneSpec()
	if spec.VMCustomization.Password != "" {
		t.Errorf("password = %q, want empty in key-only mode", spec.VMCustomization.Password)
	}
	if spec.VMCustomization.IsUpdateVMPassword || spec.VMCustomization.UpdatePassword {
		t.Error("key-only mode must not request a guest password reset")
	}
}

// TestBuildCloneSpecJSONShape round-trips the payload through
// encoding/json and asserts that the on-the-wire shape matches the
// reference playbook (the reference provisioning workflow) AND the
// real-world working body captured on the FC farm. This catches
// regressions where a future struct change accidentally drops a
// required field, changes a type (e.g. int → string), or emits ""
// where null is required — all of which trip FC's strict schema
// validator with errorCode 10000001 ("请求消息格式非法").
func TestBuildCloneSpecJSONShape(t *testing.T) {
	d := &Driver{
		VMName:        "test-vm-01",
		VMDescription: "unit test",
		Location:      "urn:loc",
		CPUCount:      2, MemoryMB: 4096, DiskGB: 100,
		PortGroupURN: "urn:pg", DatastoreURN: "urn:ds",
	}
	buf, err := json.Marshal(d.buildCloneSpec())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(buf)

	// Required fields and value types from the working playbook body.
	for _, want := range []string{
		`"name":"test-vm-01"`,
		`"description":"unit test"`,
		`"group":""`, // playbook always sends ""
		`"location":"urn:loc"`,
		`"isBindingHost":"false"`, // string, not bool
		`"autoBoot":true`,
		`"quantity":"2"`, // cpu.quantity as STRING
		`"coresPerSocket":1`,
		`"reservation":0`,
		`"weight":"1000"`, // cpu.weight as STRING
		`"limit":0`,
		`"cpuHotPlug":1`,
		`"cpuPolicy":"shared"`,
		`"cpuThreadPolicy":"prefer"`,
		`"quantityMB":"4096"`, // memory.quantityMB as STRING
		`"hugePage":"4K"`,
		`"memHotPlug":1`,
		`"datastoreUrn":"urn:ds"`,
		`"quantityGB":100`,
		`"sequenceNum":1`,
		`"pciType":"VIRTIO"`,
		`"bootOrder":1`,
		`"encrypted":"0"`,
		`"storageProtocol":"0"`,
		`"portGroupUrn":"urn:pg"`,
		`"virtIo":1`,
		`"bootOrder":3`,
		`"connectAtPowerOn":true`,
		// properties MUST be present with three explicit nulls.
		`"properties":{"bootOptions":null,"isEnableHa":null,"vmFaultProcess":null}`,
		`"osType":"Linux"`,
		`"updatePassword":false`,
		`"vmcustomizationId":null`, // null, not ""
		`"isUpdateVmPassword":false`,
		`"nicSpecification":[{"ipVersion":4,"sequenceNum":1}]`,
		`"hostname":"test-vm-01"`,
		`"password":""`, // reference body always sends this; empty when no reset is requested
	} {
		if !strings.Contains(s, want) {
			t.Errorf("clone payload missing expected substring %s\nfull payload: %s", want, s)
		}
	}

	// Sanity: vmcustomizationId must NOT be the empty string.
	if strings.Contains(s, `"vmcustomizationId":""`) {
		t.Errorf(`clone payload has vmcustomizationId="" instead of null (FC rejects with errorCode 10000001)\nfull payload: %s`, s)
	}
	// Sanity: cpu/memory numerics must NOT be emitted as bare JSON
	// numbers (the working body always quotes them).
	for _, mustNotAppear := range []string{
		`"quantity":2,`, `"weight":1000,`,
		`"quantityMB":4096,`, `"weight":40960,`,
	} {
		if strings.Contains(s, mustNotAppear) {
			t.Errorf("clone payload has unquoted numeric %s; FC expects string form\nfull payload: %s", mustNotAppear, s)
		}
	}
	// Sanity: properties MUST be present (omitting it was a previous
	// 10000001 cause).
	if !strings.Contains(s, `"properties"`) {
		t.Errorf("clone payload missing \"properties\" block; FC requires it with null sub-fields (errorCode 10000001)\nfull payload: %s", s)
	}
}

// TestBuildCloneSpecLocationOmitted verifies that when the user does
// not supply --fusioncompute-location, the `location` field is OMITTED
// from the JSON (omitempty). This is the one optional driver input
// that we genuinely omit — `description`, `group`, and `password` are
// always sent (as "" or the description flag's value) because the
// working playbook always sends them.
func TestBuildCloneSpecLocationOmitted(t *testing.T) {
	d := &Driver{
		VMName: "minimal",
		// Location intentionally empty.
		CPUCount: 2, MemoryMB: 4096, DiskGB: 100,
		PortGroupURN: "urn:pg", DatastoreURN: "urn:ds",
	}
	buf, err := json.Marshal(d.buildCloneSpec())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	s := string(buf)
	if strings.Contains(s, `"location"`) {
		t.Errorf("empty Location should be omitted from JSON; full payload: %s", s)
	}
	// These fields are ALWAYS present per the working playbook.
	for _, must := range []string{`"description":`, `"group":`, `"password":`} {
		if !strings.Contains(s, must) {
			t.Errorf("required field %s must be present in JSON (playbook always sends it); full payload: %s", must, s)
		}
	}
}

// TestBuildCloneSpecDefaultDescription verifies the clone request always
// carries a description, even when the driver was constructed without
// NewDriver (the plugin path).
func TestBuildCloneSpecDefaultDescription(t *testing.T) {
	d := &Driver{
		VMName: "minimal",
		// Whitespace-only descriptions fall back to the default.
		VMDescription: "   ",
		CPUCount:      2, MemoryMB: 4096, DiskGB: 100,
		PortGroupURN: "urn:pg", DatastoreURN: "urn:ds",
	}
	buf, err := json.Marshal(d.buildCloneSpec())
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	want := `"description":"` + defaultVMDescription + `"`
	if !strings.Contains(string(buf), want) {
		t.Errorf("clone payload missing default description %s; full payload: %s", want, buf)
	}
}

// TestBuildCloneSpecVMNameFallback verifies that an unset VMName is
// replaced with BaseDriver.MachineName so the cloned VM has a
// non-empty name (FC rejects "" with errorCode 10000001). This
// exercises the docker-machine plugin path where NewDriver() is not
// called and VMName stays at its zero value.
func TestBuildCloneSpecVMNameFallback(t *testing.T) {
	d := &Driver{
		BaseDriver: &drivers.BaseDriver{MachineName: "test-docker-machine"},
		// VMName deliberately empty.
		CPUCount: 2, MemoryMB: 4096, DiskGB: 100,
		PortGroupURN: "urn:pg", DatastoreURN: "urn:ds",
	}
	spec := d.buildCloneSpec()
	if spec.Name != "test-docker-machine" {
		t.Errorf("expected VMName fall-back to MachineName, got Name=%q", spec.Name)
	}
	if spec.VMCustomization.Hostname != "test-docker-machine" {
		t.Errorf("expected Hostname fall-back to MachineName, got %q", spec.VMCustomization.Hostname)
	}
}

// TestMapState covers the state-coercion helper.
func TestMapState(t *testing.T) {
	d := &Driver{}
	cases := []struct {
		power, status string
		want          state.State
	}{
		{"running", "running", state.Running},
		{"stopped", "stopped", state.Stopped},
		{"", "creating", state.Starting},
		{"", "starting", state.Starting},
		{"weird", "weird", state.None},
	}
	for _, c := range cases {
		got := d.mapState(c.status, c.power)
		if got != c.want {
			t.Errorf("mapState(status=%q,power=%q)=%v, want %v", c.status, c.power, got, c.want)
		}
	}
}

// TestTaskDecodingCloneResponse verifies that the JSON returned by
// FusionCompute's POST /vms/{template}/action/clone decodes into a
// Task with both the new VM URI (uri) and the task tracker
// (taskUri) populated. Previously we conflated the two — polling
// `task.URI` (the VM) instead of `task.TaskURI` caused the driver to
// spin forever GET-ing the VM URN.
func TestTaskDecodingCloneResponse(t *testing.T) {
	body := []byte(`{
		"uri": "/service/sites/1/vms/i-000001B0",
		"taskUri": "/service/sites/1/tasks/abc-123",
		"status": "running",
		"progress": 0
	}`)
	var t1 Task
	if err := json.Unmarshal(body, &t1); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if t1.URI != "/service/sites/1/vms/i-000001B0" {
		t.Errorf("URI = %q, want VM URN", t1.URI)
	}
	if t1.TaskURI != "/service/sites/1/tasks/abc-123" {
		t.Errorf("TaskURI = %q, want task tracker", t1.TaskURI)
	}
	// Test that polling response (which has no `uri` for the VM)
	// still decodes correctly — `uri` is omitempty.
	pollBody := []byte(`{
		"status": "success",
		"progress": 100,
		"result": "/service/sites/1/vms/i-000001B0"
	}`)
	var t2 Task
	if err := json.Unmarshal(pollBody, &t2); err != nil {
		t.Fatalf("unmarshal poll response: %v", err)
	}
	if t2.Status != "success" || t2.Progress != 100 {
		t.Errorf("poll response: status=%q progress=%d, want success/100", t2.Status, t2.Progress)
	}
}

func TestNewDriverAndMachineID(t *testing.T) {
	d := NewDriver("node-1", "/tmp/store")
	if d.DriverName() != DriverName {
		t.Fatalf("DriverName=%q", d.DriverName())
	}
	if d.GetSSHUsername() != "root" {
		t.Fatalf("SSH user=%q", d.GetSSHUsername())
	}
	d.VMMoRef = "/service/sites/1/vms/i-1"
	id, err := d.GetMachineId()
	if err != nil || id != d.VMMoRef {
		t.Fatalf("GetMachineId=%q err=%v", id, err)
	}
	if err := d.Upgrade(); err == nil {
		t.Fatal("Upgrade should be unsupported")
	}
}

func TestGetURLJoinHostPort(t *testing.T) {
	d := NewDriver("n", "/tmp")
	d.IPAddr = "10.1.2.3"
	u, err := d.GetURL()
	if err != nil || u != "tcp://10.1.2.3:2376" {
		t.Fatalf("url=%q err=%v", u, err)
	}
	d.IPAddr = "2001:db8::1"
	u, err = d.GetURL()
	if err != nil || u != "tcp://[2001:db8::1]:2376" {
		t.Fatalf("ipv6 url=%q err=%v", u, err)
	}
}

func TestPublicSSHKeyPath(t *testing.T) {
	d := NewDriver("n", "/tmp/fc-machine")
	d.SSHKeyPath = "/tmp/id_rsa"
	if d.publicSSHKeyPath() != "/tmp/id_rsa.pub" {
		t.Fatalf("got %q", d.publicSSHKeyPath())
	}
}

// TestEnsureSSHKeyFromPrivateKey verifies an operator-supplied private key is
// written to the machine store, its public key is derived, and the driver no
// longer keeps a second copy of the private key in its serialized state.
func TestEnsureSSHKeyFromPrivateKey(t *testing.T) {
	store := t.TempDir()
	d := NewDriver("key-node", store)

	kp, err := libssh.NewKeyPair()
	if err != nil {
		t.Fatalf("generate test key: %v", err)
	}
	d.SSHPrivateKey = string(pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: kp.PrivateKey}))

	if err := d.ensureSSHKey(); err != nil {
		t.Fatalf("ensureSSHKey: %v", err)
	}

	want := filepath.Join(store, "machines", "key-node", "id_rsa")
	if got := d.GetSSHKeyPath(); got != want {
		t.Fatalf("SSH key path = %q, want %q", got, want)
	}
	if d.BaseDriver.SSHKeyPath != want {
		t.Errorf("BaseDriver.SSHKeyPath = %q, want %q", d.BaseDriver.SSHKeyPath, want)
	}

	info, err := os.Stat(want)
	if err != nil {
		t.Fatalf("stat private key: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0600 {
		t.Errorf("private key mode = %o, want 0600", perm)
	}

	pub, err := os.ReadFile(want + ".pub")
	if err != nil {
		t.Fatalf("read public key: %v", err)
	}
	if strings.TrimSpace(string(pub)) != strings.TrimSpace(string(kp.PublicKey)) {
		t.Errorf("derived public key does not match generated key pair")
	}

	if d.SSHPrivateKey != "" {
		t.Error("SSHPrivateKey should be cleared after it is materialized")
	}
}

// TestEnsureSSHKeyExplicitPathMustExist verifies the driver does not silently
// generate a new key at a user-specified path (that key would not be trusted
// by the template).
func TestEnsureSSHKeyExplicitPathMustExist(t *testing.T) {
	d := NewDriver("n", t.TempDir())
	d.SSHKeyPath = filepath.Join(t.TempDir(), "missing-id_rsa")

	err := d.ensureSSHKey()
	if err == nil {
		t.Fatal("expected an error for a missing explicit key path")
	}
	if !strings.Contains(err.Error(), "does not exist") {
		t.Fatalf("error = %v, want a clear missing-key message", err)
	}
}

// TestEnsureSSHKeyRejectsInvalidPrivateKey verifies parsing happens before
// writing, so a bad key never leaves a partial key pair behind.
func TestEnsureSSHKeyRejectsInvalidPrivateKey(t *testing.T) {
	store := t.TempDir()
	d := NewDriver("bad-key", store)
	d.SSHPrivateKey = "not a private key"

	if err := d.ensureSSHKey(); err == nil {
		t.Fatal("expected an error for an invalid private key")
	}
	if _, err := os.Stat(filepath.Join(store, "machines", "bad-key", "id_rsa")); !os.IsNotExist(err) {
		t.Fatalf("invalid key must not be written, stat err=%v", err)
	}
}

// TestSSHPortFixed verifies the SSH port is always 22, regardless of any
// value a legacy saved config may carry: there is no
// --fusioncompute-ssh-port flag.
func TestSSHPortFixed(t *testing.T) {
	d := NewDriver("n", "/tmp")
	d.SSHPort = 2222
	if p, err := d.GetSSHPort(); err != nil || p != DefaultSSHPort {
		t.Fatalf("GetSSHPort = %d, err=%v; want %d", p, err, DefaultSSHPort)
	}

	raw := []byte(`{"SSHPort":2222,"MachineName":"n"}`)
	if err := json.Unmarshal(raw, d); err != nil {
		t.Fatal(err)
	}
	if d.SSHPort != DefaultSSHPort {
		t.Fatalf("unmarshaled SSHPort = %d, want %d", d.SSHPort, DefaultSSHPort)
	}
	if p, err := d.GetSSHPort(); err != nil || p != DefaultSSHPort {
		t.Fatalf("GetSSHPort after unmarshal = %d, err=%v; want %d", p, err, DefaultSSHPort)
	}
}

func TestUnmarshalJSON(t *testing.T) {
	d := NewDriver("n", "/tmp")
	raw := []byte(`{"DCSHostname":"dcs.example.com","DCSUsername":"admin","MachineName":"n"}`)
	if err := json.Unmarshal(raw, d); err != nil {
		t.Fatal(err)
	}
	if d.DCSHostname != "dcs.example.com" || d.DCSUsername != "admin" {
		t.Fatalf("unmarshaled %+v", d)
	}
	if d.SkipTLSVerify {
		t.Fatal("legacy configs without skipTlsVerify must verify by default")
	}
	if !d.legacySkipTLSVerify {
		t.Fatal("a config without skipTlsVerify must be flagged as legacy")
	}
}

func TestUnmarshalJSONTLSConfigPresence(t *testing.T) {
	tests := []struct {
		name   string
		raw    string
		skip   bool
		legacy bool
	}{
		{
			name:   "legacy config without the key",
			raw:    `{"DCSHostname":"dcs.example.com","MachineName":"n"}`,
			legacy: true,
		},
		{
			name: "current config with verification enabled",
			raw:  `{"DCSHostname":"dcs.example.com","SkipTLSVerify":false,"MachineName":"n"}`,
		},
		{
			name: "current config with skip enabled",
			raw:  `{"DCSHostname":"dcs.example.com","SkipTLSVerify":true,"MachineName":"n"}`,
			skip: true,
		},
		{
			name: "camelCase key is also recognized",
			raw:  `{"DCSHostname":"dcs.example.com","skipTlsVerify":true,"MachineName":"n"}`,
			skip: true,
		},
		{
			name: "partial payload without a VRM host",
			raw:  `{"MachineName":"n","StorePath":"/tmp"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			d := NewDriver("n", "/tmp")
			if err := json.Unmarshal([]byte(tt.raw), d); err != nil {
				t.Fatalf("unmarshal: %v", err)
			}
			if d.SkipTLSVerify != tt.skip {
				t.Fatalf("SkipTLSVerify = %v, want %v", d.SkipTLSVerify, tt.skip)
			}
			if d.legacySkipTLSVerify != tt.legacy {
				t.Fatalf("legacySkipTLSVerify = %v, want %v", d.legacySkipTLSVerify, tt.legacy)
			}
		})
	}
}

type fakeDriverOptions map[string]interface{}

func (o fakeDriverOptions) String(key string) string {
	if v, ok := o[key].(string); ok {
		return v
	}
	return ""
}

func (o fakeDriverOptions) StringSlice(key string) []string {
	if v, ok := o[key].([]string); ok {
		return v
	}
	return nil
}

func (o fakeDriverOptions) Int(key string) int {
	if v, ok := o[key].(int); ok {
		return v
	}
	return 0
}

func (o fakeDriverOptions) Bool(key string) bool {
	if v, ok := o[key].(bool); ok {
		return v
	}
	return false
}

// TestSetConfigFromFlagsSkipTLSVerify verifies the skipTlsVerify flag is read
// from the driver options Rancher/docker-machine pass in.
func TestSetConfigFromFlagsSkipTLSVerify(t *testing.T) {
	base := func() fakeDriverOptions {
		return fakeDriverOptions{
			"fusioncompute-dcs-hostname":   "dcs.example.com",
			"fusioncompute-dcs-username":   "admin",
			"fusioncompute-dcs-password":   "secret",
			"fusioncompute-dcs-site-uri":   "/service/sites/1",
			"fusioncompute-template-id":    "tpl",
			"fusioncompute-port-group-urn": "urn:pg",
			"fusioncompute-datastore-urn":  "urn:ds",
		}
	}

	t.Run("default verifies", func(t *testing.T) {
		d := NewDriver("n", "/tmp")

		if err := d.SetConfigFromFlags(base()); err != nil {
			t.Fatalf("SetConfigFromFlags: %v", err)
		}
		if d.SkipTLSVerify {
			t.Fatal("verification must be enabled when skipTlsVerify is not set")
		}
	})

	t.Run("skip enabled", func(t *testing.T) {
		d := NewDriver("n", "/tmp")
		opts := base()
		opts["fusioncompute-skip-tls-verify"] = true

		if err := d.SetConfigFromFlags(opts); err != nil {
			t.Fatalf("SetConfigFromFlags: %v", err)
		}
		if !d.SkipTLSVerify {
			t.Fatal("fusioncompute-skip-tls-verify=true was not applied")
		}
	})

	t.Run("create clears the legacy removal fallback", func(t *testing.T) {
		d := NewDriver("n", "/tmp")
		// A driver can be loaded from legacy state before flags are applied;
		// Create must not inherit the removal-only fallback.
		if err := json.Unmarshal([]byte(`{"DCSHostname":"old.example.com","MachineName":"n"}`), d); err != nil {
			t.Fatalf("unmarshal legacy config: %v", err)
		}
		if !d.legacySkipTLSVerify {
			t.Fatal("legacy config should be flagged before flags are applied")
		}

		if err := d.SetConfigFromFlags(base()); err != nil {
			t.Fatalf("SetConfigFromFlags: %v", err)
		}
		if d.legacySkipTLSVerify {
			t.Fatal("SetConfigFromFlags must clear the legacy removal fallback")
		}
		if d.SkipTLSVerify {
			t.Fatal("verification must be enabled when skipTlsVerify is not set")
		}
	})
}

// TestSkipTLSVerifyFlagDefault verifies the flag exists and defaults to false,
// meaning certificate verification is on unless explicitly disabled.
func TestSkipTLSVerifyFlagDefault(t *testing.T) {
	d := NewDriver("n", "/tmp")

	for _, flag := range d.GetCreateFlags() {
		if f, ok := flag.(mcnflag.BoolFlag); ok && f.Name == "fusioncompute-skip-tls-verify" {
			if got, ok := f.Default().(bool); !ok || got {
				t.Fatalf("fusioncompute-skip-tls-verify default = %#v, want false", f.Default())
			}
			return
		}
	}
	t.Fatal("fusioncompute-skip-tls-verify flag not found")
}

// TestVMDescriptionFlagDefault verifies the VM description flag exposes the
// driver default to the CLI (and to Rancher's generated machine config).
func TestVMDescriptionFlagDefault(t *testing.T) {
	d := NewDriver("n", "/tmp")

	for _, flag := range d.GetCreateFlags() {
		if f, ok := flag.(mcnflag.StringFlag); ok && f.Name == "fusioncompute-vm-description" {
			if f.Default() != defaultVMDescription {
				t.Fatalf("fusioncompute-vm-description default = %#v, want %q", f.Default(), defaultVMDescription)
			}
			return
		}
	}
	t.Fatal("fusioncompute-vm-description flag not found")
}

// TestSetConfigFromFlagsVMDescription verifies a custom description is applied
// while an omitted value preserves the driver default.
func TestSetConfigFromFlagsVMDescription(t *testing.T) {
	base := func() fakeDriverOptions {
		return fakeDriverOptions{
			"fusioncompute-dcs-hostname":   "dcs.example.com",
			"fusioncompute-dcs-username":   "admin",
			"fusioncompute-dcs-password":   "secret",
			"fusioncompute-dcs-site-uri":   "/service/sites/1",
			"fusioncompute-template-id":    "tpl",
			"fusioncompute-port-group-urn": "urn:pg",
			"fusioncompute-datastore-urn":  "urn:ds",
		}
	}

	t.Run("default preserved", func(t *testing.T) {
		d := NewDriver("n", "/tmp")

		if err := d.SetConfigFromFlags(base()); err != nil {
			t.Fatalf("SetConfigFromFlags: %v", err)
		}
		if d.VMDescription != defaultVMDescription {
			t.Fatalf("VMDescription = %q, want %q", d.VMDescription, defaultVMDescription)
		}
	})

	t.Run("custom description", func(t *testing.T) {
		d := NewDriver("n", "/tmp")
		opts := base()
		opts["fusioncompute-vm-description"] = "custom description"

		if err := d.SetConfigFromFlags(opts); err != nil {
			t.Fatalf("SetConfigFromFlags: %v", err)
		}
		if d.VMDescription != "custom description" {
			t.Fatalf("VMDescription = %q, want %q", d.VMDescription, "custom description")
		}
	})
}

// TestNewClientTLSVerification covers skipTlsVerify: verification is enabled
// by default, and skipTlsVerify=true opts out for self-signed VRMs.
func TestNewClientTLSVerification(t *testing.T) {
	d := NewDriver("n", "/tmp")

	c, err := d.newClient()
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	tr, ok := c.hc.Transport.(*http.Transport)
	if !ok || tr.TLSClientConfig == nil {
		t.Fatalf("expected an *http.Transport with a TLS config, got %#v", c.hc.Transport)
	}
	if tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("default must verify the VRM certificate")
	}

	d.SkipTLSVerify = true
	c, err = d.newClient()
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}
	tr = c.hc.Transport.(*http.Transport)
	if !tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("skipTlsVerify=true must skip certificate verification")
	}
}

const (
	testSiteURI = "/service/sites/1"
	testVMURI   = testSiteURI + "/vms/i-00000001"
	testTaskURI = "/service/tasks/1"
)

// fcTLSFixture serves the Remove() calls (session auth, forceStop, task poll,
// delete) over a self-signed TLS certificate, like a factory VRM.
type fcTLSFixture struct {
	server  *httptest.Server
	deleted atomic.Bool
}

func newFCTLSFixture(t *testing.T) *fcTLSFixture {
	t.Helper()
	f := &fcTLSFixture{}
	mux := http.NewServeMux()
	mux.HandleFunc("/service/session", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Auth-Token", "test-token")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc(testVMURI+"/action/forceStop", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"taskUri":%q}`, testTaskURI)
	})
	mux.HandleFunc(testTaskURI, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"success","progress":100}`)
	})
	mux.HandleFunc(testVMURI, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodDelete {
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		f.deleted.Store(true)
		w.WriteHeader(http.StatusNoContent)
	})
	f.server = httptest.NewTLSServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fcTLSFixture) hostPort(t *testing.T) (string, int) {
	t.Helper()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(f.server.URL, "https://"))
	if err != nil {
		t.Fatalf("split fixture URL %q: %v", f.server.URL, err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("parse fixture port %q: %v", port, err)
	}
	return host, n
}

func (f *fcTLSFixture) driver(t *testing.T, skipTLSVerify bool) *Driver {
	t.Helper()
	host, port := f.hostPort(t)
	d := NewDriver("test-machine", t.TempDir())
	d.DCSHostname = host
	d.DCSPort = port
	d.DCSUsername = "admin"
	d.DCSPassword = "secret"
	d.DCSSiteURI = testSiteURI
	d.VMMoRef = testVMURI
	d.SkipTLSVerify = skipTLSVerify
	return d
}

// TestRemoveHonorsSkipTLSVerify exercises the complete Remove() path against a
// self-signed VRM: skipTlsVerify=true must delete the machine and the default
// must reject the certificate before any API call succeeds.
func TestRemoveHonorsSkipTLSVerify(t *testing.T) {
	t.Run("skip enabled deletes over self-signed TLS", func(t *testing.T) {
		f := newFCTLSFixture(t)
		d := f.driver(t, true)

		if err := d.Remove(); err != nil {
			t.Fatalf("Remove with skipTlsVerify=true: %v", err)
		}
		if !f.deleted.Load() {
			t.Fatal("VM was not deleted")
		}
		if d.VMMoRef != "" {
			t.Fatalf("VMMoRef = %q after remove, want empty", d.VMMoRef)
		}
	})

	t.Run("verification rejects self-signed TLS", func(t *testing.T) {
		f := newFCTLSFixture(t)
		d := f.driver(t, false)

		err := d.Remove()
		if err == nil {
			t.Fatal("Remove succeeded against a self-signed certificate with verification enabled")
		}
		if !strings.Contains(err.Error(), "certificate") {
			t.Fatalf("Remove error = %v, want a certificate verification failure", err)
		}
		if f.deleted.Load() {
			t.Fatal("VM must not be deleted when verification fails")
		}
	})
}

// TestRemoveLegacyConfigSkipsTLSVerification covers machines created by
// v0.2.0-beta.4 or earlier: their state has no skipTlsVerify value, so Remove
// must keep the skip-verify behavior those machines were provisioned with.
func TestRemoveLegacyConfigSkipsTLSVerification(t *testing.T) {
	f := newFCTLSFixture(t)
	host, port := f.hostPort(t)

	raw := fmt.Sprintf(
		`{"MachineName":"test-machine","StorePath":%q,"DCSHostname":%q,"DCSPort":%d,"DCSUsername":"admin","DCSPassword":"secret","DCSSiteURI":%q,"VMMoRef":%q}`,
		t.TempDir(), host, port, testSiteURI, testVMURI,
	)

	d := NewDriver("test-machine", t.TempDir())
	if err := json.Unmarshal([]byte(raw), d); err != nil {
		t.Fatalf("unmarshal legacy config: %v", err)
	}
	if d.SkipTLSVerify {
		t.Fatal("the persisted field must stay false; the fallback is removal-only")
	}
	if !d.legacySkipTLSVerify {
		t.Fatal("legacy config was not detected")
	}

	if err := d.Remove(); err != nil {
		t.Fatalf("Remove with a legacy config: %v", err)
	}
	if !f.deleted.Load() {
		t.Fatal("VM from a legacy config was not deleted")
	}
}

// TestSSHPrivateKeyNotPersisted guards the json:"-" tag: libmachine saves the
// driver state before Create, so the key contents must never reach config.json.
func TestSSHPrivateKeyNotPersisted(t *testing.T) {
	d := NewDriver("n", "/tmp")
	d.SSHPrivateKey = "super-secret-private-key"

	raw, err := json.Marshal(d)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(raw), d.SSHPrivateKey) {
		t.Fatal("private key contents must not be serialized into the machine config")
	}
}

// TestGenerateRandomPassword verifies length, per-class coverage, allowed
// charset, and that two calls differ.
func TestGenerateRandomPassword(t *testing.T) {
	a, err := generateRandomPassword(generatedPasswordLength)
	if err != nil {
		t.Fatal(err)
	}
	b, err := generateRandomPassword(generatedPasswordLength)
	if err != nil {
		t.Fatal(err)
	}
	if len(a) != generatedPasswordLength {
		t.Fatalf("len=%d, want %d", len(a), generatedPasswordLength)
	}
	if a == b {
		t.Errorf("two generated passwords are identical (%q)", a)
	}

	var hasUpper, hasLower, hasDigit, hasSymbol bool
	for _, r := range a {
		switch {
		case strings.ContainsRune(passwordUpperChars, r):
			hasUpper = true
		case strings.ContainsRune(passwordLowerChars, r):
			hasLower = true
		case strings.ContainsRune(passwordDigitChars, r):
			hasDigit = true
		case strings.ContainsRune(passwordSymbolChars, r):
			hasSymbol = true
		default:
			t.Errorf("password %q contains a character outside the allowed classes: %q", a, r)
		}
	}
	if !(hasUpper && hasLower && hasDigit && hasSymbol) {
		t.Errorf("password %q must contain upper/lower/digit/symbol (got %v/%v/%v/%v)",
			a, hasUpper, hasLower, hasDigit, hasSymbol)
	}
}

// TestGenerateRandomPasswordMinLength verifies a requested length below the
// number of classes is raised so every class is still represented.
func TestGenerateRandomPasswordMinLength(t *testing.T) {
	pw, err := generateRandomPassword(1)
	if err != nil {
		t.Fatal(err)
	}
	if len(pw) != 4 {
		t.Fatalf("len=%d, want 4 (one per class)", len(pw))
	}
}

// TestEnsureGeneratedPassword verifies the driver generates, stores, and
// wires the random password into the clone spec, and is a no-op when off.
func TestEnsureGeneratedPassword(t *testing.T) {
	dir := t.TempDir()
	d := NewDriver("n", dir)
	d.VMName = "n"
	d.SSHPassword = "should-be-ignored"
	d.GeneratePassword = true

	if err := d.ensureGeneratedPassword(); err != nil {
		t.Fatal(err)
	}
	if !d.SetVMPassword {
		t.Error("SetVMPassword should be forced true when generating a password")
	}
	if d.SSHPassword == "" || d.SSHPassword == "should-be-ignored" {
		t.Fatalf("expected a generated password, got %q", d.SSHPassword)
	}

	stored, err := os.ReadFile(d.ResolveStorePath(generatedPasswordFile))
	if err != nil {
		t.Fatalf("generated password file: %v", err)
	}
	if strings.TrimSpace(string(stored)) != d.SSHPassword {
		t.Errorf("stored password %q != driver password %q", strings.TrimSpace(string(stored)), d.SSHPassword)
	}

	spec := d.buildCloneSpec()
	if spec.VMCustomization.Password != d.SSHPassword {
		t.Errorf("clone spec password %q != generated %q", spec.VMCustomization.Password, d.SSHPassword)
	}
	if !spec.VMCustomization.IsUpdateVMPassword || !spec.VMCustomization.UpdatePassword {
		t.Error("clone spec must request the password reset when generating")
	}

	off := NewDriver("n2", dir)
	off.SSHPassword = "keep-me"
	if err := off.ensureGeneratedPassword(); err != nil {
		t.Fatal(err)
	}
	if off.SSHPassword != "keep-me" || off.SetVMPassword {
		t.Fatalf("ensureGeneratedPassword must be a no-op when disabled (pw=%q set=%v)", off.SSHPassword, off.SetVMPassword)
	}

	// Safety net: setVmPassword with no password supplied must generate one
	// rather than send a blank password to FC.
	auto := NewDriver("n3", dir)
	auto.VMName = "n3"
	auto.SetVMPassword = true
	if err := auto.ensureGeneratedPassword(); err != nil {
		t.Fatal(err)
	}
	if auto.SSHPassword == "" || !auto.GeneratePassword {
		t.Fatalf("setVmPassword with an empty password should auto-generate (pw=%q gen=%v)", auto.SSHPassword, auto.GeneratePassword)
	}

	// setVmPassword with an operator-supplied password and no generate flag
	// must keep that password.
	manual := NewDriver("n4", dir)
	manual.SetVMPassword = true
	manual.SSHPassword = "operator-picked"
	if err := manual.ensureGeneratedPassword(); err != nil {
		t.Fatal(err)
	}
	if manual.SSHPassword != "operator-picked" || manual.GeneratePassword {
		t.Fatalf("operator password must be kept (pw=%q gen=%v)", manual.SSHPassword, manual.GeneratePassword)
	}
}

// TestAlignResetSSHUser verifies the SSH user is forced to root only when a
// password reset is requested (FC's Linux customization targets root and
// changePassword is not permitted for other users).
func TestAlignResetSSHUser(t *testing.T) {
	reset := NewDriver("n", "/tmp")
	reset.SSHUser = "ubuntu"
	reset.SetVMPassword = true
	reset.alignResetSSHUser()
	if reset.GetSSHUsername() != "root" {
		t.Fatalf("reset on: ssh user = %q, want root", reset.GetSSHUsername())
	}
	if reset.BaseDriver.SSHUser != "root" {
		t.Fatalf("reset on: BaseDriver.SSHUser = %q, want root", reset.BaseDriver.SSHUser)
	}

	noReset := NewDriver("n", "/tmp")
	noReset.SSHUser = "ubuntu"
	noReset.alignResetSSHUser()
	if noReset.GetSSHUsername() != "ubuntu" {
		t.Fatalf("reset off: ssh user = %q, want ubuntu (unchanged)", noReset.GetSSHUsername())
	}

	empty := NewDriver("n", "/tmp")
	empty.SSHUser = ""
	empty.SetVMPassword = true
	empty.alignResetSSHUser()
	if empty.GetSSHUsername() != "root" {
		t.Fatalf("reset on, empty user: ssh user = %q, want root", empty.GetSSHUsername())
	}
}

// TestClusterIDFromLocation covers the location forms accepted by the
// driver and the anti-affinity rule naming.
func TestClusterIDFromLocation(t *testing.T) {
	cases := map[string]string{
		"urn:sites:1:clusters:17301":         "17301",
		"/service/sites/1/clusters/17301":    "17301",
		"/service/sites/1/clusters/17301/":   "17301",
		"17301":                              "17301",
		"  urn:sites:1:clusters:17301?x=1  ": "17301",
	}
	for input, want := range cases {
		got, err := clusterIDFromLocation(input)
		if err != nil {
			t.Errorf("clusterIDFromLocation(%q): %v", input, err)
			continue
		}
		if got != want {
			t.Errorf("clusterIDFromLocation(%q) = %q, want %q", input, got, want)
		}
	}

	for _, input := range []string{"", "urn:sites:1:clusters:", "/service/sites/1/vms/i-1", "urn:sites:1"} {
		if _, err := clusterIDFromLocation(input); err == nil {
			t.Errorf("clusterIDFromLocation(%q) should fail", input)
		}
	}
}

// TestFindRuleIndex verifies the rule list is matched by exact name and the
// lowest index is preferred when duplicate names already exist.
func TestFindRuleIndex(t *testing.T) {
	groups := []RuleGroup{
		{RuleName: "rancher-c-m-abcde-my-cluster-pool1", RuleIndex: 19255},
		{RuleName: "other", RuleIndex: 1},
		{RuleName: "rancher-c-m-abcde-my-cluster-pool1", RuleIndex: 19253},
	}

	index, ok := findRuleIndex(groups, "rancher-c-m-abcde-my-cluster-pool1")
	if !ok || index != 19253 {
		t.Fatalf("findRuleIndex = %d,%v; want 19253,true", index, ok)
	}
	if _, ok := findRuleIndex(groups, "rancher-c-m-abcde-my-cluster-pool2"); ok {
		t.Fatal("findRuleIndex matched a different rule name")
	}
}

// TestAffinityRuleName pins the required per-pool naming format, including
// the fallback for a new Rancher cluster whose generated id is not known yet.
func TestAffinityRuleName(t *testing.T) {
	cases := []struct {
		clusterID, clusterName, pool, want string
	}{
		{"c-m-abcde", "my-cluster", "pool1", "rancher-c-m-abcde-my-cluster-pool1"},
		{"my-cluster", "my-cluster", "pool1", "rancher-my-cluster-pool1"},
		{"", "my-cluster", "pool1", "rancher-my-cluster-pool1"},
		{"c-m-abcde", "", "pool1", "rancher-c-m-abcde-pool1"},
		{"fleet-default/my-cluster", "my cluster", "pool/1", "rancher-fleet-default-my-cluster-my-cluster-pool-1"},
	}
	for _, c := range cases {
		if got := affinityRuleName(c.clusterID, c.clusterName, c.pool); got != c.want {
			t.Errorf("affinityRuleName(%q, %q, %q) = %q, want %q", c.clusterID, c.clusterName, c.pool, got, c.want)
		}
	}
}

// TestLegacyAffinityRuleName pins the pre-Rancher-identity format so
// v0.3.0-beta.1 configs keep joining their existing rule.
func TestLegacyAffinityRuleName(t *testing.T) {
	if got := legacyAffinityRuleName("17301", "cluster-a", "pool1"); got != "17301-cluster-a-pool1" {
		t.Fatalf("legacyAffinityRuleName = %q", got)
	}
}

// TestValidateAffinity verifies an enabled anti-affinity policy requires the
// cluster location and the node-pool name used to build the rule name.
func TestValidateAffinity(t *testing.T) {
	base := func() *Driver {
		return &Driver{
			DCSHostname:        "dcs.example.com",
			DCSUsername:        "admin",
			DCSPassword:        "secret",
			DCSSiteURI:         "/service/sites/1",
			TemplateID:         "tpl",
			PortGroupURN:       "urn:pg",
			DatastoreURN:       "urn:ds",
			EnableAffinity:     true,
			RancherClusterName: "my-cluster",
		}
	}

	if err := base().validate(); err == nil {
		t.Fatal("affinity without a location should be rejected")
	}

	d := base()
	d.Location = "urn:sites:1"
	d.NodePoolName = "pool1"
	if err := d.validate(); err == nil {
		t.Fatal("affinity with an unparseable location should be rejected")
	}

	d.Location = "urn:sites:1:clusters:17301"
	d.NodePoolName = ""
	if err := d.validate(); err == nil {
		t.Fatal("affinity without a node pool name should be rejected")
	}

	d.NodePoolName = "pool1"
	d.RancherClusterName = ""
	if err := d.validate(); err != nil {
		t.Fatalf("legacy affinity config without a Rancher cluster identity should validate: %v", err)
	}

	d.RancherClusterName = "my-cluster"
	if err := d.validate(); err != nil {
		t.Fatalf("affinity with location, pool name, and Rancher cluster should validate: %v", err)
	}
}

// TestSetConfigFromFlagsAffinity verifies the new flags are read from the
// options Rancher/docker-machine pass in.
func TestSetConfigFromFlagsAffinity(t *testing.T) {
	d := NewDriver("n", "/tmp")
	opts := fakeDriverOptions{
		"fusioncompute-dcs-hostname":         "dcs.example.com",
		"fusioncompute-dcs-username":         "admin",
		"fusioncompute-dcs-password":         "secret",
		"fusioncompute-dcs-site-uri":         "/service/sites/1",
		"fusioncompute-template-id":          "tpl",
		"fusioncompute-port-group-urn":       "urn:pg",
		"fusioncompute-datastore-urn":        "urn:ds",
		"fusioncompute-location":             "urn:sites:1:clusters:17301",
		"fusioncompute-enable-affinity":      true,
		"fusioncompute-node-pool-name":       "pool1",
		"fusioncompute-rancher-cluster-id":   "c-m-abcde",
		"fusioncompute-rancher-cluster-name": "my-cluster",
	}

	if err := d.SetConfigFromFlags(opts); err != nil {
		t.Fatalf("SetConfigFromFlags: %v", err)
	}
	if !d.EnableAffinity || d.NodePoolName != "pool1" ||
		d.RancherClusterID != "c-m-abcde" || d.RancherClusterName != "my-cluster" {
		t.Fatalf("EnableAffinity=%v NodePoolName=%q RancherClusterID=%q RancherClusterName=%q",
			d.EnableAffinity, d.NodePoolName, d.RancherClusterID, d.RancherClusterName)
	}
}

// TestBuildCloneSpecRuleIndex verifies ruleIndex is only sent when set and is
// emitted as a number, as returned by the rule-group list.
func TestBuildCloneSpecRuleIndex(t *testing.T) {
	d := &Driver{
		VMName:   "affinity-vm",
		CPUCount: 2, MemoryMB: 4096, DiskGB: 100,
		PortGroupURN: "urn:pg", DatastoreURN: "urn:ds",
		EnableAffinity: true,
	}

	spec := d.buildCloneSpec()
	buf, err := json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if strings.Contains(string(buf), `"ruleIndex"`) {
		t.Fatalf("ruleIndex must be omitted when unset; payload: %s", buf)
	}

	spec.VMConfig.Properties.RuleIndex = 19253
	buf, err = json.Marshal(spec)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	if !strings.Contains(string(buf), `"ruleIndex":19253`) {
		t.Fatalf("expected numeric ruleIndex in payload, got: %s", buf)
	}
}

// fcAffinityFixture serves the session, cluster, rule-list and rule-create
// calls used by the anti-affinity flow over self-signed TLS, like a factory
// VRM. It caps each rule-group page so pagination is exercised.
type fcAffinityFixture struct {
	server    *httptest.Server
	pageSize  int
	newIndex  int
	omitTotal bool

	mu         sync.Mutex
	ruleGroups []RuleGroup
	putCount   int
	putBody    []byte
}

func newFCAffinityFixture(t *testing.T, pageSize, newIndex int, groups []RuleGroup) *fcAffinityFixture {
	t.Helper()
	f := &fcAffinityFixture{
		pageSize:   pageSize,
		newIndex:   newIndex,
		ruleGroups: append([]RuleGroup(nil), groups...),
	}
	mux := http.NewServeMux()
	mux.HandleFunc("/service/session", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("X-Auth-Token", "test-token")
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc(testSiteURI+"/clusters/17301", func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"name":"cluster-a"}`)
			return
		}
		if r.Method != http.MethodPut {
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}

		body, _ := io.ReadAll(r.Body)
		f.mu.Lock()
		f.putCount++
		f.putBody = body
		f.ruleGroups = append(f.ruleGroups, RuleGroup{
			RuleName:  "rancher-c-m-abcde-my-cluster-pool1",
			RuleIndex: f.newIndex,
			RuleType:  drsRuleTypeAntiAffinity,
		})
		f.mu.Unlock()
		w.WriteHeader(http.StatusOK)
	})
	mux.HandleFunc(testSiteURI+"/clusters/17301/rulegroups", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "unexpected method", http.StatusMethodNotAllowed)
			return
		}
		if got := r.URL.Query().Get("clusterID"); got != "17301" {
			http.Error(w, "missing clusterID", http.StatusBadRequest)
			return
		}
		if got := r.URL.Query().Get("ruleType"); got != strconv.Itoa(drsRuleTypeAntiAffinity) {
			http.Error(w, "missing ruleType", http.StatusBadRequest)
			return
		}
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))

		f.mu.Lock()
		total := len(f.ruleGroups)
		var page []RuleGroup
		if offset < total {
			end := offset + f.pageSize
			if end > total {
				end = total
			}
			page = append([]RuleGroup(nil), f.ruleGroups[offset:end]...)
		}
		var data []byte
		if f.omitTotal {
			data, _ = json.Marshal(struct {
				Groups []RuleGroup `json:"groups"`
			}{Groups: page})
		} else {
			data, _ = json.Marshal(struct {
				Total  int         `json:"total"`
				Groups []RuleGroup `json:"groups"`
			}{Total: total, Groups: page})
		}
		f.mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	})
	f.server = httptest.NewTLSServer(mux)
	t.Cleanup(f.server.Close)
	return f
}

func (f *fcAffinityFixture) driver(t *testing.T) *Driver {
	t.Helper()
	host, port, err := net.SplitHostPort(strings.TrimPrefix(f.server.URL, "https://"))
	if err != nil {
		t.Fatalf("split fixture URL %q: %v", f.server.URL, err)
	}
	n, err := strconv.Atoi(port)
	if err != nil {
		t.Fatalf("parse fixture port %q: %v", port, err)
	}
	d := NewDriver("machine-1", t.TempDir())
	d.DCSHostname = host
	d.DCSPort = n
	d.DCSUsername = "admin"
	d.DCSPassword = "secret"
	d.DCSSiteURI = testSiteURI
	d.Location = "urn:sites:1:clusters:17301"
	d.EnableAffinity = true
	d.NodePoolName = "pool1"
	d.RancherClusterID = "c-m-abcde"
	d.RancherClusterName = "my-cluster"
	d.SkipTLSVerify = true
	return d
}

// TestEnsureAffinityRuleReusesExistingRule verifies the driver walks every
// page of the rule-group list and reuses an existing rule without creating a
// duplicate.
func TestEnsureAffinityRuleReusesExistingRule(t *testing.T) {
	f := newFCAffinityFixture(t, 2, 19255, []RuleGroup{
		{RuleName: "other-1", RuleIndex: 1},
		{RuleName: "other-2", RuleIndex: 2},
		{RuleName: "rancher-c-m-abcde-my-cluster-pool1", RuleIndex: 19253},
	})
	d := f.driver(t)
	c, err := d.newClient()
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}

	index, name, err := d.ensureAffinityRule(c)
	if err != nil {
		t.Fatalf("ensureAffinityRule: %v", err)
	}
	if name != "rancher-c-m-abcde-my-cluster-pool1" || index != 19253 {
		t.Fatalf("rule = %q/%d, want rancher-c-m-abcde-my-cluster-pool1/19253", name, index)
	}
	if f.putCount != 0 {
		t.Fatalf("existing rule must not be created again (PUT count=%d)", f.putCount)
	}
}

// TestEnsureAffinityRulePaginatesWhenTotalMissing verifies the driver keeps
// walking pages when FusionCompute omits `total` instead of stopping after
// the first page and missing an existing rule.
func TestEnsureAffinityRulePaginatesWhenTotalMissing(t *testing.T) {
	f := newFCAffinityFixture(t, 2, 19255, []RuleGroup{
		{RuleName: "other-1", RuleIndex: 1},
		{RuleName: "other-2", RuleIndex: 2},
		{RuleName: "rancher-c-m-abcde-my-cluster-pool1", RuleIndex: 19253},
	})
	f.omitTotal = true
	d := f.driver(t)
	c, err := d.newClient()
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}

	index, name, err := d.ensureAffinityRule(c)
	if err != nil {
		t.Fatalf("ensureAffinityRule: %v", err)
	}
	if name != "rancher-c-m-abcde-my-cluster-pool1" || index != 19253 {
		t.Fatalf("rule = %q/%d, want rancher-c-m-abcde-my-cluster-pool1/19253", name, index)
	}
	if f.putCount != 0 {
		t.Fatalf("existing rule must not be created again (PUT count=%d)", f.putCount)
	}
}

// TestEnsureAffinityRuleLegacyNameFallback verifies a machine config created
// before the Rancher identity fields still reuses its existing
// FusionCompute-based rule instead of creating a second rule.
func TestEnsureAffinityRuleLegacyNameFallback(t *testing.T) {
	f := newFCAffinityFixture(t, 2, 19255, []RuleGroup{
		{RuleName: "17301-cluster-a-pool1", RuleIndex: 19253},
	})
	d := f.driver(t)
	d.RancherClusterID = ""
	d.RancherClusterName = ""
	c, err := d.newClient()
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}

	index, name, err := d.ensureAffinityRule(c)
	if err != nil {
		t.Fatalf("ensureAffinityRule: %v", err)
	}
	if name != "17301-cluster-a-pool1" || index != 19253 {
		t.Fatalf("rule = %q/%d, want 17301-cluster-a-pool1/19253", name, index)
	}
	if f.putCount != 0 {
		t.Fatalf("legacy rule must not be created again (PUT count=%d)", f.putCount)
	}
}

// TestEnsureAffinityRuleCreatesRule verifies a missing rule is created with
// the FusionCompute request shape and its new index is read back.
func TestEnsureAffinityRuleCreatesRule(t *testing.T) {
	oldDelay := affinityRuleSettleDelay
	affinityRuleSettleDelay = 0
	t.Cleanup(func() { affinityRuleSettleDelay = oldDelay })

	f := newFCAffinityFixture(t, 2, 19255, nil)
	d := f.driver(t)
	c, err := d.newClient()
	if err != nil {
		t.Fatalf("newClient: %v", err)
	}

	index, name, err := d.ensureAffinityRule(c)
	if err != nil {
		t.Fatalf("ensureAffinityRule: %v", err)
	}
	if name != "rancher-c-m-abcde-my-cluster-pool1" || index != 19255 {
		t.Fatalf("rule = %q/%d, want rancher-c-m-abcde-my-cluster-pool1/19255", name, index)
	}
	if f.putCount != 1 {
		t.Fatalf("PUT count = %d, want 1", f.putCount)
	}

	var body struct {
		DRSSetting struct {
			DRSRules []struct {
				OperationType int      `json:"operationType"`
				RuleName      string   `json:"ruleName"`
				RuleIndex     string   `json:"ruleIndex"`
				RuleType      int      `json:"ruleType"`
				VMs           []string `json:"vms"`
			} `json:"drsRules"`
		} `json:"drsSetting"`
	}
	if err := json.Unmarshal(f.putBody, &body); err != nil {
		t.Fatalf("decode PUT body: %v (body=%s)", err, f.putBody)
	}
	if len(body.DRSSetting.DRSRules) != 1 {
		t.Fatalf("expected 1 DRS rule, got %d", len(body.DRSSetting.DRSRules))
	}
	rule := body.DRSSetting.DRSRules[0]
	if rule.OperationType != drsOperationAddRule || rule.RuleType != drsRuleTypeAntiAffinity {
		t.Fatalf("operationType=%d ruleType=%d", rule.OperationType, rule.RuleType)
	}
	if rule.RuleName != "rancher-c-m-abcde-my-cluster-pool1" || rule.RuleIndex != "" || len(rule.VMs) != 0 {
		t.Fatalf("unexpected rule payload: %+v", rule)
	}
}
