# rancher-huawei-fusioncompute-node-provider

An open-source Rancher node driver for **Huawei FusionCompute** (formerly DCS),
shipped as a monorepo with two artifacts that are built and released together:

1. **`docker-machine-driver-fusioncompute`** — a docker-machine node-driver binary.
   Rancher downloads and runs it to clone a Linux VM from a FusionCompute template,
   then SSHes in to install Docker (RKE2/K3s in Rancher). The same binary also works
   directly with `docker-machine create -d fusioncompute …`.
2. **`ui/`** — a Rancher UI extension (Vue 3, shell v3) that renders a custom
   machine-pool form and populates the Template / Datastore / Cluster / Port Group
   fields **live** from the FusionCompute API.

> **Read this first — the template matters.** The driver clones an existing
> FusionCompute **template**; it does not install an OS. If the template does not
> satisfy the [VM template requirements](#vm-template-requirements), `Create` still
> clones the VM but then fails to connect and (by default) deletes the VM.

---

## TL;DR — install v0.3.2

The patch release ([v0.3.2](https://github.com/chris-ng-1987/rancher-huawei-fusioncompute-node-provider/releases/tag/v0.3.2))
refreshes the UI extension's build dependencies to clear all open high-severity
Dependabot advisories; there are no driver, API, or UI behavior changes. It includes the
v0.3.1 dependency refresh and the v0.3.0 anti-affinity feature set: a UI toggle, rule
lookup/reuse, and `vmConfig.properties.ruleIndex` on clone so a pool's VMs stay mutually
exclusive. Rules use the Rancher/K3s/RKE2 cluster identity
(`rancher-<cluster-id>-<cluster-name>-<node-pool-name>`); pools created by
`v0.3.0-beta.1` keep their legacy rule name, and the beta.2 truncated-identity bug is
repaired when an existing cluster is opened and saved. It includes everything from the
stable [v0.3.1](https://github.com/chris-ng-1987/rancher-huawei-fusioncompute-node-provider/releases/tag/v0.3.1),
[v0.3.0](https://github.com/chris-ng-1987/rancher-huawei-fusioncompute-node-provider/releases/tag/v0.3.0)
and [v0.2.0](https://github.com/chris-ng-1987/rancher-huawei-fusioncompute-node-provider/releases/tag/v0.2.0)
releases. It publishes the linux/amd64 driver binary and the UI bundle. The manifests in
`deploy/` already point at those artifacts — no build is needed.
Prerequisites: Rancher 2.15+, a template that meets the
[VM template requirements](#vm-template-requirements), a DNS name for the VRM whose
certificate Rancher trusts, and `kubectl` access to the cluster that hosts Rancher.

```bash
# 1. Replace vrm.example.com in deploy/proxyendpoint.yaml with your VRM DNS name
#    (a bare IP cannot be allow-listed; see "Live dropdowns" below).

# 2. Register the node driver, UI extension, and proxy allow-list
kubectl --context=<rancher-local> apply -f deploy/nodedriver.yaml
kubectl --context=<rancher-local> apply -f deploy/uiplugin.yaml
kubectl --context=<rancher-local> apply -f deploy/proxyendpoint.yaml

# 3. Wait until the UI bundle is cached (the UIPlugin reports "cached")
kubectl -n cattle-ui-plugin-system get uiplugin fusioncompute -w
```

Then create a **FusionCompute** cloud credential (**Cluster Management → Cloud
Credentials**) and add a node pool with the custom machine-pool form. On arm64, change
`spec.url` in `nodedriver.yaml` to the `linux_arm64` asset and replace `spec.checksum`
with its sha256 from [`checksums.txt`](https://github.com/chris-ng-1987/rancher-huawei-fusioncompute-node-provider/releases/download/v0.3.2/checksums.txt).
See [Deploy on Rancher](#deploy-on-rancher) for the full details.

---

## Repository layout

```
.
├── driver/                      # Go module: the docker-machine node driver
│   ├── main.go                  #   plugin entry point
│   ├── driver.go                #   Driver struct, CLI flags, validation, GetIP/GetState/…
│   ├── client.go                #   FusionCompute REST client (auth, sites, clone, tasks)
│   ├── lifecycle.go             #   Create/Remove/Start/Stop/Restart/Kill + SSH key install
│   ├── driver_test.go           #   unit tests (no live host required)
│   ├── build.sh / Makefile
│   └── go.mod / go.sum
├── ui/                          # Rancher UI extension (Vue 3)
│   ├── pkg/fusioncompute/       #   the extension package Rancher loads
│   │                            #   (Cloud Credential + machine-pool forms)
│   └── scripts/build-extension.sh
├── deploy/                      # Rancher CRs that register the driver + UI
│   ├── nodedriver.yaml          #   NodeDriver (download URL, credential fields)
│   ├── uiplugin.yaml            #   UIPlugin (delivers the custom forms)
│   ├── proxyendpoint.yaml       #   ProxyEndpoint (allow-list for the live dropdowns)
│   └── fusioncomputeconfig.yaml #   example RKE machine config
├── .github/workflows/           # CI + release pipelines
├── Makefile                     # root convenience targets
└── README.md
```

The Go module path is
`github.com/chris-ng-1987/rancher-huawei-fusioncompute-node-provider/driver`.

---

## VM template requirements

Prepare the template **before** converting it to a template in FusionCompute. The
driver clones the selected template, boots the clone, then connects as the configured
SSH user — using either the supplied private key or a one-time password — and hands the
host to docker-machine/Rancher.

1. **Linux guest with sshd on port 22.** The SSH port is hard-coded to `22` — there
   is no setting to override it.
2. **Initial access for the configured SSH user.** This is the account configured for
   the machine pool — **not necessarily root**; use whatever account the template
   provisions (e.g. `ubuntu`). Choose one of:
   - **Supply a private key (key-only).** Set `sshPrivateKey` (Rancher) or
     `--fusioncompute-ssh-private-key` (standalone) to an unencrypted private key.
     The template account's `authorized_keys` must already contain the matching public
     key. The driver writes the private key to the machine store and uses it for the
     initial login; no password is sent to FusionCompute. Key auth works under
     `PermitRootLogin prohibit-password`.
   - **Use the template's existing password once.** Supply `sshPassword` without
     `setVmPassword`: the driver logs in with that account's existing password and
     appends its generated public key. This is the default non-key flow.
   - **Reset the password on first boot.** The driver asks FusionCompute to reset the
     guest OS password. FusionCompute resets the **root** account only (the clone API
     has no username field and the reset is not permitted for other users), so the
     driver logs in as `root`. The template's sshd must then allow root password
     login:
     ```
     # /etc/ssh/sshd_config (or a drop-in under /etc/ssh/sshd_config.d/)
     PermitRootLogin yes
     PasswordAuthentication yes
     ```
     then `systemctl restart sshd`. Verify with
     `sshd -T | grep -iE 'permitrootlogin|passwordauthentication'`.
   - **Pre-bake the generated key.** Bake the driver's generated public key into the
     template account's `authorized_keys` and provision with no password.
3. **The FusionCompute VM-agent installed.** The clone sends `vmCustomization.hostname`
   and, on reset, `vmCustomization.password`; FusionCompute can only apply that
   customization if the guest has the **FusionCompute VM-agent** installed. Install
   the VM-agent in the template before converting it to a template.
4. **It must be a template (`isTemplate`).** The UI lists templates for the
   *Template* dropdown, and the driver clones from the template's VM id.
5. **Network.** The cloned NIC is attached to the chosen *Port Group* and obtains its
   address via DHCP — required for a node pool, where every VM needs its own unique
   address. The template's guest must accept DHCP on that port group.

Without a usable login the clone succeeds but the key install fails with
`ssh: unable to authenticate, attempted methods [none password]` — either the supplied
password for the configured SSH user is wrong, or (on the reset path) root password
auth is disabled (`PermitRootLogin no`/`prohibit-password`). In key-only mode the same
message means the template does not trust the supplied private key's public key for the
configured SSH user.

---

## How it works

1. Authenticates against `/service/session` with `X-Auth-User` / `X-Auth-Key`.
2. Uses the required FusionCompute site URI (`/service/sites/<id>`); there is no auto-discovery.
3. When anti-affinity is enabled, lists the cluster's DRS rules and creates the
   per-pool `ruleType=2` rule only if it does not exist, then includes its
   `ruleIndex` in the clone request.
4. POSTs a `clone` request to `{site}/vms/{template}/action/clone` with CPU, memory,
   disk, NIC, and hostname.
5. Polls the returned async task until `progress == 100` and `status == "success"`.
6. Captures the new VM's URN, then returns the guest IP that FusionCompute reports for
   the NIC (read from the VM spec at `vmConfig.nics[0].ip`) so docker-machine can SSH in.
7. Waits for sshd. In key-only mode it verifies an authenticated key handshake; in
   password mode it logs in once with the bootstrap password and installs the generated
   public key.
8. Runs `--fusioncompute-custom-script`, when configured, over SSH before handing the host
   to Rancher. Rancher then runs the normal RKE2/K3s node init script.

```mermaid
sequenceDiagram
    autonumber
    participant Rancher as Rancher Server
    participant Driver as Node Driver
    participant VRM as FusionCompute VRM
    participant Guest as Guest VM
    participant Agent as RKE2 / K3s Agent

    Note over Rancher,Agent: Clone
    Rancher->>Driver: create host (machine config + credential)
    Driver->>VRM: POST /service/session
    VRM-->>Driver: X-Auth-Token + site
    opt anti-affinity enabled
        Note right of Driver: rule name rancher-{cluster-id}-{cluster-name}-{pool}
        Driver->>VRM: GET /clusters/{id}/rulegroups?ruleType=2 (all pages)
        VRM-->>Driver: existing anti-affinity rules (reuse lowest match)
        opt matching rule not found
            Driver->>VRM: PUT /clusters/{id} (add ruleType=2 rule)
            VRM-->>Driver: async task
            Driver->>VRM: poll task and re-read rulegroups
            VRM-->>Driver: new ruleIndex
        end
    end
    Driver->>VRM: POST action/clone (vmConfig.properties.ruleIndex when affinity is on)
    VRM-->>Driver: VM URN + task URI
    Driver->>VRM: poll task to progress 100

    Note over Rancher,Agent: Discover IP + prepare host
    Driver->>VRM: GET vmURI and read NIC IP
    Guest->>VRM: VM-Agent reports IP
    VRM-->>Driver: IP status ready
    Driver->>Guest: wait for sshd on 22
    Driver->>Guest: install SSH public key
    opt customScript configured
        Driver->>Guest: run customScript first-boot script (SSH)
    end
    Driver->>Rancher: host created

    Note over Rancher,Agent: Node init
    Rancher->>Guest: run node init script (SSH)
    Guest->>Agent: install RKE2 / K3s agent
    Agent->>Rancher: register node (bootstrap token)
    Rancher->>Agent: assign roles
    Agent->>Rancher: node Ready
```

It also implements `Remove`, `Start`, `Stop`, `Restart`, `Kill`, and `GetState`, so the
host's lifecycle is managed with `docker-machine stop/start/rm` (and the equivalent
Rancher actions).

> The guest always obtains its address via **DHCP**: a node pool is a set of VMs, so
> each node must get its own address rather than a fixed one.

---

## Build

Requirements: **Go 1.26+** for the driver and **Node 24** for the UI.

### Driver binary only

```bash
make driver          # or: cd driver && ./build.sh
```

This produces `driver/docker-machine-driver-fusioncompute`. Put it on your `$PATH`
(the binary **must** keep the `docker-machine-driver-` prefix so `docker-machine` will
discover it):

```bash
sudo mv driver/docker-machine-driver-fusioncompute /usr/local/bin/
docker-machine create -d fusioncompute --help
```

### UI extension

```bash
make ui          # or: cd ui && corepack enable && yarn install && bash ./scripts/build-extension.sh
```

This produces `ui/dist-pkg/extensions/fusioncompute/<version>/` — a `files.txt` manifest
plus the `plugin/` bundle. Rancher's `ui-plugin-catalog` controller fetches
`<endpoint>/files.txt`, then downloads each path it lists and caches the bundle
server-side.

> The UI bundle is cached **by version**. Whenever you change the UI, bump `version` in
> **both** `ui/package.json` and `ui/pkg/fusioncompute/package.json` (and the matching
> `spec.plugin.version` + `endpoint` in `deploy/uiplugin.yaml`). Reusing a version means
> Rancher never fetches your new files.

---

## Releases

Tagging a commit with `vX.Y.Z` (stable) or `vX.Y.Z-beta.N` (pre-release) triggers
`.github/workflows/release.yml`, which:

- builds `docker-machine-driver-fusioncompute` for linux/amd64, linux/arm64,
  darwin/amd64, darwin/arm64 and windows/amd64;
- builds the UI extension bundle;
- publishes a GitHub release with the binaries, the UI bundle tarball and
  `checksums.txt`; hyphenated tags are marked as **pre-releases**;
- deploys the UI extension directory tree to **GitHub Pages**, so the `UIPlugin` CR can
  fetch `https://<owner>.github.io/<repo>/extensions/fusioncompute/<version>/files.txt`.
  Previously published version directories are restored before each deployment, so a
  new (including beta) release does not remove older endpoints.

The tag must match the version in `ui/pkg/fusioncompute/package.json`; the release
workflow fails early if they differ. Bump that file and `ui/package.json` before tagging.

> GitHub Pages must be enabled for the repository (**Settings → Pages → Build and
> deployment → Source: GitHub Actions**) before the `pages` job can publish. To host the
> UI bundle elsewhere instead, publish `ui/dist-pkg/extensions/` to any static file host
> and point the `UIPlugin` endpoint at that directory.

`.github/workflows/ci.yml` runs `go vet`, `go test`, the driver build and the UI build
on every push to `main` and on pull requests.

---

## Deploy on Rancher

### 1. Register the node driver and UI

Apply the manifests in `deploy/` against the cluster that hosts Rancher
(the `--context=<rancher-local>` in the commands below):

- `nodedriver.yaml` — the `NodeDriver` (name `fusioncompute`, the binary download URL,
  checksum, and credential-field visibility/defaults).
- `uiplugin.yaml` — the `UIPlugin` that delivers the custom machine-pool form.
- `proxyendpoint.yaml` — the allow-list for the live dropdowns (see
  [Live dropdowns](#3-live-dropdowns)).

The checked-in manifests already point at the v0.3.2 release artifacts. If you
build and publish your own, update:

- `nodedriver.yaml` → `spec.url` (the binary; use the matching OS/arch release asset).
- `uiplugin.yaml` → `spec.plugin.endpoint` (the UIPlugin **directory**, no trailing
  slash and no `component.js`) and `spec.plugin.version` (must match the built extension).

```bash
kubectl --context=<rancher-local> apply -f deploy/nodedriver.yaml
kubectl --context=<rancher-local> apply -f deploy/uiplugin.yaml
kubectl --context=<rancher-local> apply -f deploy/proxyendpoint.yaml

# Watch the UI plugin become "cached"
kubectl -n cattle-ui-plugin-system get uiplugin fusioncompute -w
```

Then, in the Rancher UI, go to **Cluster Management → Drivers → Node Drivers** and confirm
**fusioncompute** is **Active** (or add it by hand with the download URL above).

The `nodedriver.yaml` annotations matter:

- `lifecycle.cattle.io/create.node-driver-controller: "true"` — required so Rancher
  auto-creates the *instrumented* dynamic schema (the Cloud Credential form) for a
  third-party driver.
- `publicCredentialFields` / `privateCredentialFields` / `optionalCredentialFields` /
  `passwordFields` / `defaults` — control visibility and defaults for fields not covered
  by the custom UI.

`spec.uiUrl` on the `NodeDriver` is intentionally **not** set: on the Rancher 2.15
dashboard it only loads the `.css` companion for provider-tile styling, not
`component.js`. The custom form is delivered through the `UIPlugin` instead.

### 2. Cloud credential

Create a FusionCompute cloud credential (**Cluster Management → Cloud Credentials**). It
holds the VRM connection details — host/port, username, password, and the required site
URI (`/service/sites/<id>`) — the same inputs as the driver's connection settings (see the
[flag reference](#flag-reference)). If the host already carries an explicit port it wins
over the port setting.

The form also has a **Skip TLS certificate verification** checkbox. It is off by default,
so the driver verifies the VRM certificate against the trust store on the host running
Rancher. Enable it only for self-signed VRM certificates. This option controls the Go
driver's provisioning API calls only; Rancher's meta proxy (used for the live dropdowns)
always verifies the certificate.

Machines created by `v0.2.0-beta.4` or earlier were provisioned with verification always
disabled and their saved state has no `skipTlsVerify` value. When one of those machines is
removed with a newer driver, `Remove` keeps that creation-time behavior (and logs a
warning), so upgrading the node driver does not strand existing machines behind an x509
error. Machines created by `v0.2.0-beta.5` and later always persist the effective setting.

### 3. Live dropdowns

The Template, Datastore, Cluster, and Port Group pickers are searchable selects populated
from the FusionCompute API when the form loads. The form reads the credential, logs in,
and lists templates (VMs flagged as templates), datastores, clusters, and port groups.
Each option value is exactly what the driver expects: the template's VM id, and full URNs
for the datastore, cluster, and port group.

Requests go through Rancher's **server-side** `/meta/proxy` (`$shell.proxy.request()`), so
the browser never talks to FusionCompute directly. Two things must be true or the
dropdowns come back empty (the form still renders, with a warning banner):

**a. The VRM must be allow-listed.** Rancher 2.15 authors this as `ProxyEndpoint` CRs
(`management.cattle.io/v3`, `spec.routes[].domain`). A bare IP **cannot** be allow-listed
— Rancher validates each domain against a regex whose final label must start with a
letter, so `192.0.2.50` is rejected with `should match '<regex>'`. An IP-addressed VRM
therefore needs a DNS name that resolves from the Rancher server; put that name in both
the `ProxyEndpoint` and the credential's host. Earlier Rancher releases used node-driver
allow-lists / the global `whitelist-domains` setting, so keep the VRM in
`nodedriver.yaml`'s `whitelistDomains` as well if you must support both.

**b. Rancher must trust the VRM's TLS certificate (and the cert must name the host you
dial).** Rancher's proxy always verifies the upstream certificate and has no skip-verify
option, even if the credential's `skipTlsVerify` option is enabled for the Go driver. A
factory VRM serves a self-signed certificate whose CN/SAN are the generated `vrmcaserver<hex>`
name, so a ProxyEndpoint request fails first on trust and then on
`no alternative certificate subject name matches target hostname`.

Fix this either by re-issuing the VRM certificate with `DNS:<name>` in its SAN, or by
putting a TLS-terminating reverse proxy in front of the VRM that presents a certificate
for a DNS name you control and forwards to the VRM with verification off. Trust that
certificate's CA in Rancher, point a DNS name at the proxy, and use that name as the
credential's host. (A self-contained nginx reverse-proxy setup is a common way to do
this; it is intentionally out of scope for this repository.)

> Diagnosing failures: allow-list denial and an upstream/TLS failure both surface to the
> browser as a failed request. Rancher's server log distinguishes them —
> `Failed to proxy: invalid host: <host>` = not allow-listed;
> `http: proxy error: x509: certificate signed by unknown authority` = TLS trust failure.

### 4. The machine-pool form

The UI extension renders the machine pool in sections:

- **Machine** — vCPU, memory, and system-disk size (unit-aware numeric inputs).
- **Placement** — Template and Datastore (live selects), Cluster (live select), and a
  **Keep the VMs in this pool mutually exclusive (anti-affinity)** toggle.
- **Network** — Port Group (the guest obtains its address via DHCP).
- **Access** — choose **Authentication**:
  1. **SSH private key** → paste an unencrypted private key. The driver writes it to the
     machine store (`id_rsa`, mode `0600`), derives the matching public key, and uses it
     for the initial login. The template must already trust that public key for the SSH
     user; no password is sent to FusionCompute. Mutually exclusive with the
     password/reset options and with `sshKeyPath`.
  2. **Username and password**, reset off → the SSH user and the template's *existing*
     password for that account (use the template's own user — **not necessarily root**)
     are used once to install the driver's generated key; leave the password blank if the
     template already trusts the key.
  3. **Username and password**, reset on, generate → the driver generates a random
     password (stored on the node); no password field is shown.
  4. **Username and password**, reset on, no generate → the value entered is the *new*
     password FusionCompute resets on first boot.
- **First-boot script** — optional `customScript` that runs over SSH after key
  installation and before Rancher's RKE2/K3s node init script.
- **Advanced** — the remaining driver settings via the generic `<Questions>` renderer.

When a password reset is on, the SSH user is hidden: FusionCompute resets **root** and the
driver logs in as root for the key install and later logins. SSH port and key path are
hidden (SSH is always 22 and a path-based key is for standalone docker-machine); the
**SSH private key** authentication mode is the Rancher-native key-only option.

### Anti-affinity

Enable **Keep the VMs in this pool mutually exclusive (anti-affinity)** to stop a machine
pool's VMs from sharing a FusionCompute host. The driver:

1. uses the **Rancher/K3s/RKE2 cluster** identity and **Cluster (Location)** (the
   FusionCompute cluster that hosts the rule);
2. builds the rule name `rancher-<cluster-id>-<cluster-name>-<node-pool-name>` from the
   Rancher cluster ID, Rancher cluster name, and machine-pool name. For a newly created
   cluster whose generated ID is not available yet, the ID falls back to the name and the
   duplicate segment is omitted: `rancher-<cluster-name>-<node-pool-name>`;
3. pages through `GET {cluster}/rulegroups?...&ruleType=2` and reuses the rule when that
   exact name already exists;
4. otherwise creates it with `PUT {cluster}` and the `drsSetting.drsRules` body
   (`operationType=2`, `ruleType=2`, empty `vms`);
5. re-reads the rule list to obtain the new `ruleIndex` and sends it as
   `vmConfig.properties.ruleIndex` in every clone.

All VMs in one pool therefore join the same rule, while each pool gets its own rule.
The driver never deletes the rule; it remains on the cluster after the pool is removed.
The setting applies to VMs cloned after it is saved; machines already provisioned for the
pool are not retroactively moved into the rule. For a config created outside the UI, set
`nodePoolName`, `rancherClusterId`, and `rancherClusterName` (or the matching
`--fusioncompute-*` flags); `location` is required when affinity is enabled. Machine
configs created by `v0.3.0-beta.1` have no Rancher identity fields yet; the driver keeps
their legacy `<fc-cluster-id>-<fc-cluster-name>-<node-pool-name>` rule name so existing
pools can still scale. Edit and save the pool to adopt the new `rancher-...` name; VMs
already in the legacy rule are not moved automatically. Machine configs created by
`v0.3.0-beta.2` can contain a truncated Rancher cluster name (the first character typed
before the cluster name finished changing). Opening and saving the cluster repairs that
prefix value; VMs already using the truncated rule are not moved automatically.

`deploy/fusioncomputeconfig.yaml` is a ready-to-edit example `FusioncomputeConfig`.

---

## Use with `docker-machine` (standalone)

The same binary works without Rancher:

```bash
docker-machine create -d fusioncompute \
  --fusioncompute-dcs-hostname="vrm.example.com" \
  --fusioncompute-dcs-port="7443" \
  --fusioncompute-dcs-username="admin" \
  --fusioncompute-dcs-password="$DCS_PASSWORD" \
  --fusioncompute-dcs-site-uri="/service/sites/1" \
  --fusioncompute-template-id="i-00000001" \
  --fusioncompute-cpu=4 \
  --fusioncompute-memory-mb=8192 \
  --fusioncompute-disk-gb=250 \
  --fusioncompute-port-group-urn="urn:sites:1:dvswitchs:1:portgroups:1" \
  --fusioncompute-datastore-urn="urn:sites:1:datastores:1" \
  --fusioncompute-location="urn:sites:1:clusters:1" \
  --fusioncompute-enable-affinity \
  --fusioncompute-node-pool-name="pool1" \
  --fusioncompute-rancher-cluster-id="c-m-abcde" \
  --fusioncompute-rancher-cluster-name="my-cluster" \
  --fusioncompute-generate-password=true \
  --fusioncompute-ssh-user=root \
  my-node-01
```

`--fusioncompute-dcs-hostname` may also embed the port (`vrm.example.com:7443`), in which
case `--fusioncompute-dcs-port` is ignored.

For access to the new guest, choose one mode:

- `--fusioncompute-ssh-private-key="$FUSIONCOMPUTE_SSH_PRIVATE_KEY"` — key-only access.
  Pass the unencrypted private key contents (prefer the environment variable over a
  command-line argument so the key doesn't land in shell history or the process list).
  The driver writes it to `<machine>/id_rsa` (mode `0600`), derives `id_rsa.pub`, and
  uses the key for the initial login. The template must already trust the matching public
  key for `--fusioncompute-ssh-user`; no password is sent to FusionCompute. Mutually
  exclusive with the password/reset options and `--fusioncompute-ssh-key-path`.
- `--fusioncompute-generate-password=true` — the driver generates a random root password,
  resets it on first boot via FusionCompute's guest customization
  (`vmCustomization.password` + `isUpdateVmPassword=true`), persists it at
  `<machine>/fusioncompute-generated-password` (mode `0600`), and then installs
  `id_rsa.pub` using it; or
- `--fusioncompute-ssh-password` with `--fusioncompute-set-vm-password` — the same flow
  with an operator-chosen password. Setting `--fusioncompute-set-vm-password` with no
  password also auto-generates one, so a blank password is never sent.

The password flows require the template to support FusionCompute guest customization.
With none of the options above, the template must already trust the generated
`id_rsa.pub`. Private keys must be unencrypted: libmachine cannot prompt for or decrypt a
passphrase-protected key.

The reset always targets the **root** account. FusionCompute's `vmCustomization` has no
username field, and its `changePassword` action is only permitted for root on Linux, so
when a reset is requested the driver forces `--fusioncompute-ssh-user=root`.

If `Create` fails after the clone (e.g. the key install times out), the driver deletes the
VM so a failed create does not leave an orphan in FusionCompute. Set
`--fusioncompute-keep-failed-vm=true` to keep it for debugging.

### Custom first-boot script

`--fusioncompute-custom-script` runs a shell script over SSH at the end of `Create()`,
after the driver has installed its SSH key and **before** libmachine/Rancher runs the node
init script. It runs once per VM creation and does not replace Rancher's RKE2/K3s
system-agent init script.

Use it for pre-RKE2 host preparation such as expanding the system disk, setting the
hostname, or installing CA certificates:

```bash
#!/bin/bash
set -e
sgdisk -e /dev/sda >/dev/null 2>&1 || true
growpart /dev/sda 3 || true
btrfs filesystem resize max /.snapshots || true
```

The script is plain text. The value is written to `bash -s` on stdin, so quotes,
`$`, and newlines are preserved; it runs as root. With a non-root
`--fusioncompute-ssh-user`, the driver runs `sudo -n bash -s`, which requires
passwordless sudo. Do not reboot inside the script: the SSH session drops and `Create`
fails. The script is part of the Rancher machine config, so do not store secrets in it;
use a secret/URL-based mechanism for confidential data.

Rancher 2.12+ handles this field as a mounted file when the NodeDriver has the
annotation from `deploy/nodedriver.yaml`:

```yaml
nodedriver.cattle.io/file-to-field-aliases: customScript:customScript
```

Rancher then writes the field to the per-machine files secret and passes
`/path/to/machine/files/customScript` to the driver, which reads the file. Older Rancher
releases ignore the annotation and pass the inline script. CLI users can pass an explicit
file with `--fusioncompute-custom-script=file:///path/to/script`.

### Reading the provisioning logs

Rancher's `--custom-install-script` (the generated RKE2/K3s system-agent init script) is
separate from this driver's optional `customScript`. In the `machine-provision` job log,
the line

```text
Provisioning with custom install script via SSH, not installing Docker...
```

means Rancher is about to upload that init script to the guest as
`/tmp/install_script.sh` and run it with `sudo sh`. "Not installing Docker" only means
docker-machine skips its normal Docker Engine install; it does **not** mean the node init
is skipped. After it, the guest should have `/tmp/install_script.sh` and a running
`rancher-system-agent`.

The driver's own messages name the optional field explicitly:

```text
FusionCompute: no customScript configured; skipping optional first-boot script
FusionCompute: running optional customScript first-boot script ...
FusionCompute: customScript completed
FusionCompute: driver Create() finished ...; handing back to docker-machine/Rancher (Rancher's node init runs outside this driver)
```

The driver cannot log that Rancher's init script was uploaded or executed: that happens
inside `rancher-machine` after `Create()` returns. Use the `machine-provision` job log and
the guest-side artifacts above to confirm it.

Every flag also accepts an environment variable (see the table below).

---

## Flag reference

| Flag                                  | Env var                       | Required | Description                                  |
|---------------------------------------|-------------------------------|----------|----------------------------------------------|
| `--fusioncompute-dcs-hostname`        | `FUSIONCOMPUTE_DCS_HOSTNAME`  | yes      | FusionCompute API host (may include `:port`) |
| `--fusioncompute-dcs-port`            | `FUSIONCOMPUTE_DCS_PORT`      | no       | API TCP port (default `7443`; ignored when hostname already includes `:port`) |
| `--fusioncompute-dcs-username`        | `FUSIONCOMPUTE_DCS_USERNAME`  | yes      | `X-Auth-User`                                |
| `--fusioncompute-dcs-password`        | `FUSIONCOMPUTE_DCS_PASSWORD`  | yes      | `X-Auth-Key`                                 |
| `--fusioncompute-dcs-site-uri`        | `FUSIONCOMPUTE_DCS_SITE_URI`  | yes      | FusionCompute site URI, e.g. `/service/sites/1` (no auto-discovery) |
| `--fusioncompute-skip-tls-verify`     | `FUSIONCOMPUTE_SKIP_TLS_VERIFY`| no      | Skip VRM TLS certificate verification (default `false`: verify the certificate; enable only for self-signed certificates) |
| `--fusioncompute-template-id`         | `FUSIONCOMPUTE_TEMPLATE_ID`   | yes      | Template (or source VM) ID to clone from     |
| `--fusioncompute-cpu`                 | `FUSIONCOMPUTE_CPU`           | no       | vCPU count (default `2`)                     |
| `--fusioncompute-memory-mb`           | `FUSIONCOMPUTE_MEMORY_MB`     | no       | RAM in MB (default `4096`)                   |
| `--fusioncompute-disk-gb`             | `FUSIONCOMPUTE_DISK_GB`       | no       | Boot disk in GB (default `250`)              |
| `--fusioncompute-port-group-urn`      | `FUSIONCOMPUTE_PORT_GROUP_URN`| yes      | NIC port-group URN                           |
| `--fusioncompute-datastore-urn`       | `FUSIONCOMPUTE_DATASTORE_URN` | yes      | Destination datastore URN                    |
| `--fusioncompute-location`            | `FUSIONCOMPUTE_LOCATION`      | no       | FusionCompute location (cluster) URN; required when affinity is enabled |
| `--fusioncompute-enable-affinity`     | `FUSIONCOMPUTE_ENABLE_AFFINITY`| no      | Keep a node pool's VMs mutually exclusive via one DRS anti-affinity rule (default `false`) |
| `--fusioncompute-node-pool-name`      | `FUSIONCOMPUTE_NODE_POOL_NAME`| no       | Pool segment of the anti-affinity rule name; required when affinity is enabled (the Rancher UI sets it automatically) |
| `--fusioncompute-rancher-cluster-id`  | `FUSIONCOMPUTE_RANCHER_CLUSTER_ID`| no    | Rancher/K3s/RKE2 cluster ID used in the anti-affinity rule name (e.g. `c-m-abcde`); the Rancher UI sets it automatically |
| `--fusioncompute-rancher-cluster-name`| `FUSIONCOMPUTE_RANCHER_CLUSTER_NAME`| no  | Rancher/K3s/RKE2 cluster name used in the anti-affinity rule name; the Rancher UI sets it automatically |
| `--fusioncompute-vm-description`      | `FUSIONCOMPUTE_VM_DESCRIPTION`| no       | Description shown on the cloned VM (default `Provisioned by docker-machine-driver-fusioncompute`) |
| `--fusioncompute-ssh-user`            | `FUSIONCOMPUTE_SSH_USER`      | no       | OS user docker-machine SSHes in as (default `root`) |
| `--fusioncompute-ssh-private-key`     | `FUSIONCOMPUTE_SSH_PRIVATE_KEY`| no      | Unencrypted private key contents for key-only initial access; template must already trust the matching public key. Mutually exclusive with the password/reset and key-path options |
| `--fusioncompute-ssh-key-path`        | `FUSIONCOMPUTE_SSH_KEY_PATH`  | no       | Path to a pre-provisioned private key on the host running the driver; template must already trust the matching public key. Mutually exclusive with `--fusioncompute-ssh-private-key` |
| `--fusioncompute-ssh-password`        | `FUSIONCOMPUTE_SSH_PASSWORD`  | no       | Guest password: the template's existing credential, or the new one to reset with `--fusioncompute-set-vm-password`. Used only as a one-time bootstrap to install the SSH key |
| `--fusioncompute-set-vm-password`     | `FUSIONCOMPUTE_SET_VM_PASSWORD`| no      | Send `isUpdateVmPassword=true` so FC applies the password on first boot |
| `--fusioncompute-generate-password`   | `FUSIONCOMPUTE_GENERATE_PASSWORD`| no    | Generate a random guest password, reset it on clone, and store it at `<machine>/fusioncompute-generated-password` (overrides `--fusioncompute-ssh-password`) |
| `--fusioncompute-keep-failed-vm`      | `FUSIONCOMPUTE_KEEP_FAILED_VM`| no       | Keep the cloned VM if provisioning fails after the clone (default: delete it to avoid orphans) |
| `--fusioncompute-custom-script`       | `FUSIONCOMPUTE_CUSTOM_SCRIPT` | no       | Optional user first-boot script (`customScript`) to run over SSH at the end of `Create()`, before Rancher's RKE2/K3s init script. Runs once per VM |

> The SSH port is fixed at `22` — FusionCompute templates provisioned by this driver always
> run sshd on 22, so there is no flag to override it.

> In Rancher, `sshPrivateKey` is part of the `FusioncomputeConfig` machine config. The UI
> masks it and the driver clears it from its own state after writing `<machine>/id_rsa`,
> but the CR itself still contains the key — treat it as sensitive and restrict RBAC
> accordingly. For a shared operator-managed key, prefer `sshKeyPath` with the private key
> mounted into the Rancher container and its public key baked into the template.

---

## Limitations

- Single NIC, single boot disk. Extend `buildCloneSpec` if you need more.
- Anti-affinity requires FusionCompute DRS rule groups (`ruleType=2`) and a named machine
  pool. The driver reuses/creates the pool's rule but does not delete it when the pool is
  removed.
- TLS verification is skipped by the Go driver. Rancher's server-side proxy does **not**
  skip verification — see [live dropdowns](#3-live-dropdowns).
- The driver assumes FusionCompute API version `v8.1`. Adjust `fcAPIVersion` in
  `driver/client.go` for other versions.

---

## Contributing

Pull requests are welcome. Before opening one, run:

```bash
make vet test     # driver: go vet + go test
make driver       # driver: build
make ui           # UI: build the extension bundle (needs Node 24)
```

CI runs the same checks.

## License

Apache License 2.0 — see [LICENSE](LICENSE).

FusionCompute is a trademark of Huawei Technologies Co., Ltd. This project is an
independent, community-maintained integration and is not affiliated with or endorsed by
Huawei or SUSE/Rancher.
