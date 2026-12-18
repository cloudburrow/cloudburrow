# Bring your own cloud: run the compute on your AWS or Azure VM

CloudBurrow can run an instance's compute (its kind cluster and the containers it starts) on a VM
in **your own AWS account or Azure subscription**, while the APIs, the console, the metadata
server and every endpoint stay on your machine (#2209). It is for teams moving to Google Cloud,
and for startups whose credits, reserved capacity or GPUs are on AWS or Azure, who want to build
and test against Google's APIs now on compute they already pay for.

Everything is point and click in the console, with a CLI equivalent for each step. You never
install a cloud CLI, write a policy, open a port or manage an SSH key.

> **Not yet tested against real AWS or Azure.** Every flow below is tested against local fakes
> that speak each cloud's API (see [Testing](#how-it-is-tested)); the first run against the real
> clouds is the user's: [Test it on your account](#test-it-on-your-account) lists the clicks and
> what each should show. Report anything that differs.
>
> **The VM becomes the instance's compute through phase 1's engine**
> ([remote-compute.md](remote-compute.md#a-vm-cloudburrow-provisioned)). When a create, start or
> resize leaves the VM running, the engine signs in with the VM's key from the keychain, checks
> its Docker and records it as the instance's compute; the instance's next `up` runs its cluster
> there. A cluster already running on this machine stays where it is until the instance is
> stopped and started again, and its state does not move with it.

## 1. Connect a cloud

Open **Settings and utilities** (the gear) > **Compute**, or go to `/settings/compute`. The page
asks for the instance's admin token once per tab: a workload in the cluster can reach the
console, and this page acts on your cloud account.

**Connect AWS**

- **Sign in with IAM Identity Center.** Paste your AWS access portal URL (IAM Identity Center >
  Settings > *AWS access portal URL*) and the Identity Center region. CloudBurrow opens AWS's own
  page in your browser and shows a code; confirm the code there. Then pick the account and role.
  CloudBurrow never sees your password.
- **Use an access key instead**, for an account without IAM Identity Center: paste an access key
  ID and secret (and a session token if it is temporary).

**Connect Azure**

- **Sign in with Microsoft.** Microsoft's own sign-in page opens in your browser (the MSAL
  interactive browser flow that azidentity's `InteractiveBrowserCredential` is built on). Then
  pick the subscription the VM is billed to. A tenant is optional.

After connecting, CloudBurrow checks the permissions it needs and, in the Create wizard, names any
that are missing in plain words (below).

**Permissions for your administrator.** If your account may not do everything CloudBurrow needs
(a permission set or an IAM user with limited rights, or an Azure account that is not an Owner or
Contributor of the subscription), CloudBurrow ships the least-privilege grant, and never applies
it itself. Each Connect card has **Permissions CloudBurrow needs**, and the Create wizard, when its
check finds something missing, offers **Get the IAM policy (custom role) for your administrator**
for that connection's account. The dialog has the document to **Download** or **Copy**, how to
apply it, click by click, and each action with why:

- **AWS: an IAM policy** (`cloudburrow-aws-policy.json`, named `CloudBurrowCompute`) for the IAM
  Identity Center permission set you sign in with (an inline policy) or the IAM user whose access
  key you use. The EC2, pricing and Session Manager actions are on any resource; the IAM ones only
  on CloudBurrow's own Session Manager role and instance profile (`cloudburrow-*-ssm`):
  `iam:PassRole` only to EC2 (`iam:PassedToService`), and `iam:AttachRolePolicy` and
  `DetachRolePolicy` only for `AmazonSSMManagedInstanceCore` (`iam:PolicyARN`). `iam:GetRole` and
  `iam:SimulatePrincipalPolicy` let the permission check run.
- **Azure: a custom role** (`cloudburrow-azure-role.json`, named *CloudBurrow compute*) in the
  form the portal's *Add custom role > Start from JSON* and the REST API take, assignable at the
  connection's subscription only, with every action listed and no wildcard. Then assign it to
  the account that signs in.

CLI: `cloudburrow cloud policy aws`, `cloudburrow cloud policy azure --subscription ID` or
`cloudburrow cloud policy --connection azure-<subscription>` prints the document, the actions
with why and the steps; `--out FILE` writes the document alone.

CLI:

```sh
cloudburrow cloud connect aws --start-url https://d-1234567890.awsapps.com/start --sso-region us-east-1
cloudburrow cloud connect aws --access-key          # reads the key from the terminal, never echoed
cloudburrow cloud connect azure [--tenant T] [--subscription ID]
cloudburrow cloud disconnect aws-111122223333        # removes the credentials from the keychain
```

## 2. Create the VM

**Create VM** opens a wizard with four choices, and the price before anything is made:

1. **Region**: the closest to you is chosen first (from this machine's time zone and the tz
   database's coordinates; nothing is asked of the network).
2. **Size**, as presets:

   | Preset | AWS | Azure |
   |---|---|---|
   | Small: 4 vCPU, 16 GB | `m7i.xlarge` | `Standard_D4s_v5` |
   | Medium: 16 vCPU, 64 GB | `m7i.4xlarge` | `Standard_D16s_v5` |
   | Large: 32 vCPU, 128 GB | `m7i.8xlarge` | `Standard_D32s_v5` |
   | GPU | `g6.xlarge`: 4 vCPU, 16 GB, 1 × NVIDIA L4, the same GPU as Google's G2 | `Standard_NC4as_T4_v3`: 4 vCPU, 28 GB, 1 × NVIDIA T4. Azure lists no NVIDIA L4 VM, so this is the nearest that runs NVIDIA's standard data-centre driver. The wizard says so. |

3. **Auto-stop** after idle time: never, 30 minutes, or 1, 2, 4 or 8 hours (CLI: any duration up
   to a week). It can be changed later, on Compute capacity.
4. **Connection**, how CloudBurrow reaches the VM:
   - **Session Manager: nothing open to the internet** (AWS, the default). The VM's SSM agent
     dials out to AWS Systems Manager, and CloudBurrow reaches the VM's SSH through
     [Session Manager port forwarding](https://docs.aws.amazon.com/systems-manager/latest/userguide/session-manager-working-with-sessions-start.html#sessions-remote-port-forwarding):
     the security group allows nothing inbound. CloudBurrow speaks Session Manager's data-channel
     protocol itself, so you install no plugin. The VM gets an IAM role with AWS's
     `AmazonSSMManagedInstanceCore` policy.
   - **SSH from your address only** (Azure, which has no Session Manager, and AWS's fallback for
     a network that blocks Session Manager): the firewall allows TCP 22 from your public address
     alone, and follows your address when it changes (see
     [Security model](#security-model)).

The **Monthly estimate** beside the form is the on-demand Linux price per hour from the cloud's
own pricing API (the AWS Price List API, Azure's Retail Prices API) times 730 hours, plus the
disk. The CLI prints the same before it asks to create.

**Create** then shows its progress, step by step: permissions, your public address, the keys,
network, firewall, image, VM, boot. A failure rolls back whatever was made, and says why:

- **a missing permission**: which, and why it is needed; nothing is left behind;
- **quota or capacity**: choose a smaller size or another region, or request quota in the cloud's
  console; nothing is left behind;
- **the sign-in expired**: connect again.

CLI:

```sh
cloudburrow cloud create --size medium --auto-stop 1h   # prints the price, then asks
cloudburrow cloud create --region eu-west-1 --size gpu --yes
cloudburrow cloud create --connect ssh --yes              # AWS over SSH from your address
```

## 3. Compute capacity

**Compute capacity** (`/compute-capacity`, also in Settings and utilities) shows each VM with
its state, region, machine type, price per hour, external IP, connection (Session Manager, or
the one address SSH is open to and when it was set) and auto-stop. There:

- **Size slider**: move it (by mouse or the arrow keys) through Small, Medium, Large and GPU;
  the price, and its difference from now, follow the slider. Within a family it is **Resize**:
  AWS resizes a stopped instance, so a running one is stopped, resized and started again; Azure
  resizes in place where the hardware allows, else deallocates, resizes and starts. The disk, and
  the cluster's state on it, are kept.
- **Change VM** (to or from GPU): no cloud resizes across these families in place, as a GPU VM's
  NVIDIA driver and container toolkit are installed by cloud-init when it is made. The button
  reads Change VM, and its dialog shows the plan and the price before anything happens: a new VM
  of the size (`<name>-gpu` or `<name>-cpu`) in the same connection and region, with the same
  auto-stop and connection mode; the instance moved onto it with its state (as in [Move](#4-move-an-instance));
  then the old VM deleted. If the move fails, the new VM is deleted and the instance stays where
  it was. CLI: `cloudburrow cloud scale <vm> --size gpu` shows the same plan and asks.
- **Start** and **Stop**. A stopped VM keeps its disk. On Azure, Stop *deallocates*, so the
  compute is no longer billed.
- **Auto-stop**: choose another idle time and **Save**. On a running VM CloudBurrow rewrites the
  setting over its connection at once; on a stopped VM it is recorded and written when the VM
  next starts.
- **Allow my address** (SSH connections): moves the firewall's SSH rule to this machine's
  current public address now. CloudBurrow also does so before each connection and reconnection,
  and every three minutes while the instance runs.
- **Delete** (type the instance's name to confirm). A VM an instance runs on holds that
  instance's cluster and data, so Delete is refused for it (from the console, the CLI and the
  API): move the instance off first, or choose **Delete VM and this instance's data**, which asks
  for the VM's name typed back, stops the instance, and deletes its data with the VM.
- **View resources**: everything tagged `cloudburrow-instance=<name>`.

CLI: `cloudburrow cloud status|scale [<vm>] --size large|start|stop|delete|resources`,
`cloudburrow cloud set [<instance>] --auto-stop 30m` (`0` is never) and
`cloudburrow cloud allow-my-ip [<instance>]`. Each takes `--name` for the instance.

## 4. Move an instance

An instance moves, with its state, in every direction: from this machine onto a VM, from one VM
to another (in the same cloud or another: AWS to Azure), and from a VM back to this machine.
Compute capacity says where the instance runs (**Instance <name>: Runs on**).

A VM created for an instance that already runs on this machine does not take it over silently:
the instance's cluster and its state (the kind node's etcd, the volumes its pods write, Cloud SQL
data, every container and volume labelled for it) are on this machine's Docker, so Create ends
with "The VM is ready: move the instance there". **Move instance here**, on the VM's card in
Compute capacity, or the CLI, moves it:

```sh
cloudburrow cloud move lab --to lab          # onto the VM `cloud create --name lab` made
cloudburrow cloud move lab --to gpu-box      # onto another VM; gpu-box is then lab's compute
cloudburrow cloud move lab --to lab-az       # from its AWS VM to an Azure VM
cloudburrow cloud move lab --to local        # from its VM back to this machine
cloudburrow cloud move lab --to ssh://dev@build-box.example   # onto a host of your own
cloudburrow cloud move lab --resume          # an interrupted move, from where it stopped
cloudburrow cloud move lab --rollback        # or undo it
```

In the console: **Move instance here** on a VM's card (from this machine or another VM), and
**Move back to this machine** in the instance's section.

A move between two VMs (or two hosts of your own) **copies from one VM to the other directly**
(#2297): this machine only orchestrates and follows the copy, so the bytes do not cross your
own internet link twice, and you pay one cloud's egress, not two. How:

- **A key for the move alone.** The VM that dials (the source; the target when the source
  admits nothing inbound, as an AWS VM in Session Manager mode does) makes an ed25519 key with
  `ssh-keygen` in an owner-only directory (`~/.cloudburrow/cloudburrow-move-<instance>-<id>`).
  Its private half never leaves that VM and never comes to this machine. The other VM
  authorizes its public half with `restrict` (no forwarding, no terminal, no agent), an
  `expiry-time` four hours on, and a forced command that runs only the move's one pending copy:
  before each image or volume, CloudBurrow writes that copy and a fresh one-time token on the
  dialed VM over its own connection, and anything else the key asks for is refused. The
  dialer pins the dialed VM's host keys, read over CloudBurrow's verified connection.
- **The firewall, for the move.** For a VM in SSH mode, the move adds a rule of its own
  (AWS: an SSH range described "CloudBurrow VM-to-VM move", Azure: the `cloudburrow-move`
  rule) admitting the other VM's public address, beside your own. It uses only the cloud
  connection the VM was made with, and the permissions it already has. A VM in Session Manager
  mode is never opened: the other VM dials instead, or the copy goes through this machine.
- **Which address.** The VM's public address first, then the addresses the VM reports for
  itself (two VMs in one network reach each other on their private addresses). The first that
  signs in with the move's key and the pinned host key is used.
- **The same streams and checks** as a copy through this machine: `docker save` and each
  volume's tar between helper containers, compressed with `gzip -1` (with `pigz -1` in a helper
  container, on every CPU of the VM, when the node image has it, as kind's does); every
  command's exit status on both VMs is checked, gzip checks its CRC on the way in, and the image's ID is
  checked on the target after the load. The journal, resume and rollback work as below.
- **Nothing left.** When the copy ends, whatever the outcome, the key's line is removed from
  `authorized_keys`, both VMs' move directories are deleted and the firewall rule is revoked.
  A move that was killed before that leaves a key that expires by itself; the resume, the
  rollback or the next move of the instance removes it, and the firewall rule.
- **Through this machine when it must.** When the VMs cannot reach each other (no route
  between the clouds, a firewall, a VM without `ssh`), or the direct link fails part way, the
  copy goes through this machine over its two connections, as before, and the move's steps
  say why (for example *Copying through this machine, not directly from lab to lab-az: lab
  could not reach lab-az at 203.0.113.7:22 (Connection timed out): no route between them, or
  a firewall*). The last step says how the copy went.

A move to or from this machine copies through this machine's own connection to the VM.

The move, step by step (each step is a line in the console and the terminal):

1. **stop**: the instance's `up` stops (its arguments were recorded when it started). Each of
   its cluster's kind nodes stops its pods, and then drops the compressed copy of each image
   layer that its containerd has already unpacked (`ctr content prune references`), so the
   node's `/var` goes across without them (#3222). The node runs its images from the unpacked
   copies, and kind's containerd drops these copies itself after every pull. The images that
   `up` imports from the offline cache, and the kind node image's own images, kept them: in a
   default instance's node that was 978 MiB, about half of the compressed `/var` a move
   carried. Nothing is dropped while any image is still packed. A Kubernetes Engine node pool's
   nodes keep their layers, because an upgrade exports the images loaded into them;
2. **connect**: the VM is reached and checked as `up --compute` checks a host;
3. **carry**: each of the instance's containers (the kind nodes first) is committed with `docker
   commit`, which keeps a node's `/etc/kubernetes` and `/kind`, and its image goes across with
   `docker save | docker load`; each volume it mounts, and each volume labelled for the
   instance, is streamed as a tar between two helper containers; each network is made with the
   same subnets, so a kind node keeps its address, which its certificates name; each container
   is made again from its own `docker inspect` (name, labels, privileges, tmpfs, published
   ports, address, aliases, mounts). A bind mount of a path of this machine becomes a volume
   holding the path's content. Progress shows the bytes copied;
4. **ports** (a move back to this machine only): the instance's connection to the VM forwarded
   every port its containers publish to this machine, so before they start here, what is left of
   it is closed (an SSH connection whose process is gone is ended) and each of those ports is
   waited for until it is free, for at most two minutes. A port still taken then fails the move
   with the port and what holds it named, and the move rolls back to the VM, its data kept;
5. **start**: the VM is recorded as the instance's compute and `up` starts again with the same
   arguments, so it runs there;
6. **verify**: `up` must report ready, and the cluster's nodes must run on the VM;
7. **cleanup**: only then are the instance's containers, volumes and the committed images
   removed from this machine.

A failure at any of steps 2 to 6 **rolls back**: what was made at the destination is removed, the
source's record comes back, and the instance starts where it ran, as it was, with its data.
Nothing is removed from the source before the instance runs at the destination.

A move is **resumable**. Each step, and within the carry each unit (an image loaded, a volume
copied, a container made), is written to the instance's move journal (`move-journal.json`, with
the carry's own in `move-carry.json`) before the next starts. A move that was interrupted (^C, the
process killed, the laptop asleep or restarted, a dropped link) is not rolled back: the console
shows **The move … was interrupted** with **Resume move** and **Roll back move**, and the CLI has
`--resume` and `--rollback`. Resume goes on from the first unfinished unit (one cut off half way
is done again from its start); Roll back removes what was made and starts the instance where it
ran. Until then `up` refuses to start the instance, as its cluster is half carried.

The console restarts during a move, as `up` serves it;
the page follows the move's progress (`<state>/<instance>/move.json`) across the restart, and
the move runs in a process of its own (`cloudburrow cloud move`), so closing the page does not
stop it.

## 5. Use the VM's GPU

On a GPU VM (the **GPU** size), the instance's cluster schedules the VM's NVIDIA GPUs, and
Model Garden and Cloud Run run on them (#2209 round 8):

- **The node.** `up` asks the compute host's Docker whether NVIDIA's runtime is its default (the
  GPU presets make it so) and lists the GPUs with `nvidia-smi`. It then creates the kind node
  with NVIDIA's device mount (`/dev/null` at `/var/run/nvidia-container-devices/all`, NVIDIA's
  [nvkind](https://github.com/NVIDIA/nvkind) recipe), and once the node is Ready installs the
  NVIDIA Container Toolkit `1.20.2` inside it (the same pin and key as the VM's), makes NVIDIA's
  runtime containerd's default, labels the node (`cloudburrow.dev/gpu=NVIDIA-L4`,
  `cloudburrow.dev/gpu-compute-capability`) and starts NVIDIA's device plugin `v0.20.2`, which
  advertises the GPUs as `nvidia.com/gpu`. It prints `cluster gpus: 1 × NVIDIA L4 schedulable as
  nvidia.com/gpu`. A failure is a warning, not fatal: the instance runs, its GPU workloads on CPU.
  A move onto a GPU VM gives the carried node the mount (`cloudburrow cloud move`).
- **Model Garden.** A deploy with an NVIDIA accelerator type, or with no machine spec (Model
  Garden's default is an L4), runs on the cluster's GPU: vLLM and llama.cpp from their CUDA
  builds (vLLM tensor-parallel over the GPUs asked for), Text Embeddings Inference from the
  build for the GPU's compute capability (TEI publishes CUDA builds for amd64 only). The
  endpoint's deployed model names the GPU (`NVIDIA L4 (CUDA)`). What cannot run there is served on
  CPU with the reason on the deployed model: more GPUs than the cluster has, the Python runtimes
  (Hugging Face's PyTorch container, ONNX Runtime, mlx-lm), a model downloaded to the host and
  served by Docker, or a GPU gone by the time the deployment starts. A pod waiting for a GPU
  another deployment holds says *Waiting for a free NVIDIA GPU*. The console's deploy form offers
  *NVIDIA GPU in the cluster* as the Accelerator type.
- **Cloud Run.** A service, job or worker pool with `nodeSelector.accelerator` (`nvidia-l4` or
  `nvidia-rtx-pro-6000`) and an `nvidia.com/gpu` limit runs with the GPU (`gcloud run deploy
  --gpu 1 --gpu-type nvidia-l4 --no-cpu-throttling` too), under Cloud Run's rules: one GPU on one
  container, at least 4 CPU and 16 GiB with an L4 (20 CPU and 80 GiB with an RTX PRO 6000), CPU
  always allocated. A template that breaks one is refused `INVALID_ARGUMENT`; on an instance
  whose cluster has no GPU the selector is refused `UNIMPLEMENTED`, naming `cloud create --size
  gpu`. Google documents no error text for these, so the messages are CloudBurrow's
  (UNVERIFIED, re-read 2026-12-02). The GPU type selects no node: every GPU of the cluster is the VM's,
  whatever its model (Azure's GPU size has an NVIDIA T4).
- **The console.** Instance > Compute has a *GPUs in the cluster* row: the GPUs, or why they are
  not available.

UNVERIFIED (re-read 2026-12-02): no NVIDIA GPU is available here, so the toolkit inside the node, the
device plugin and the CUDA images have not run on a real GPU. The tests check each step's commands
and manifests, and a node advertising a GPU the way the device plugin does
([How it is tested](#how-it-is-tested)). Row 18 of [Test it on your account](#test-it-on-your-account)
is the first real run.

## What it costs

You pay your cloud, at its on-demand prices, for:

- **the VM while it runs**: the hourly price the wizard shows;
- **the boot disk while it exists**, running or stopped: 100 GiB gp3 on AWS, a 128 GiB Premium
  SSD (P10) on Azure;
- **the public IP**: AWS bills a public IPv4 address per hour, including while it is attached to
  a stopped instance; Azure bills a Standard static public IP per hour;
- **data transfer out** of the cloud, at its rates.

Auto-stop ends the VM's hourly charge while you are not using it. Delete ends every charge. Prices
are read live when you open the wizard or the slider; they are list prices and do not reflect
credits, savings plans or reservations.

## What it creates

Every resource carries the tag `cloudburrow-instance=<instance name>`:

| | AWS | Azure |
|---|---|---|
| Network | a VPC `10.209.0.0/16`, a subnet, an internet gateway and a route table | a resource group `cloudburrow-<name>`, a VNet `10.209.0.0/16` and a subnet |
| Firewall | a security group allowing **nothing inbound** (Session Manager), or **only TCP 22 from your public address /32** (`--connect ssh`) | a network security group allowing **only TCP 22 from your public address**, then Azure's default deny |
| Session Manager | an IAM role `cloudburrow-<name>-ssm` trusted by EC2, with `AmazonSSMManagedInstanceCore` attached, and its instance profile; not made with `--connect ssh` | none |
| VM | Ubuntu 24.04 (Canonical's image), `InstanceInitiatedShutdownBehavior=stop`, IMDSv2 required | Ubuntu 24.04 (Canonical), a system-assigned managed identity |
| Disk | an encrypted gp3 EBS root volume, deleted with the instance | a Premium SSD managed OS disk, deleted with the VM |
| Address | a public IPv4 | a Standard static public IP |
| Auto-stop | none extra: the VM shuts itself down, which stops it | a role assignment: *Virtual Machine Contributor* for the VM's own identity, scoped to that VM only, so it can deallocate itself |

**On the VM**, cloud-init installs, pinned (also in `dependencies.json` under `byoc`):

- Docker `5:29.9.3` and containerd `2.4.2` from Docker's apt repository, its signing key checked
  against Docker's published fingerprint;
- kind `v0.33.0`, checked against the release's sha256;
- on the GPU presets: NVIDIA's `580-server` driver through `ubuntu-drivers`, and the NVIDIA
  Container Toolkit `1.20.2` (its key checked), set as Docker's default runtime; the VM reboots
  once to load the driver;
- in Session Manager mode, AWS's SSM agent: Ubuntu's images ship it as the `amazon-ssm-agent`
  snap; cloud-init makes sure it is installed, enabled and running;
- auto-stop: a systemd timer that, every minute, reads the idle time from
  `/var/lib/cloudburrow/auto-stop` (minutes; `0` is never; owned by the login user, so
  CloudBurrow rewrites it when you change the setting), checks for an established SSH connection
  (CloudBurrow's tunnel is one, through Session Manager too) and stops the VM after that idle
  time. Time before the latest boot does not count. On Azure it deallocates through the VM's
  managed identity, and shuts the OS down only if that is refused.

Nothing else listens on the VM; in Session Manager mode nothing at all is reachable from the
internet.

## How to delete

**Compute capacity > Delete**, or `cloudburrow cloud delete`. CloudBurrow:

1. finds every resource tagged with the instance (on Azure, the resource group and anything
   tagged outside it, and the VM's role assignment);
2. deletes them, the VM first and the network last, waiting for each;
3. **lists again**, and reports any resource still there by type and ID. The VM's record stays,
   marked failed, so you can Delete again, or remove what is named in the cloud's own console.

A VM an instance runs on is never deleted from under it: Delete is refused, naming the instance
(`cloudburrow cloud delete` exits with the reason; the API answers 409 with `in_use_by`). Move the
instance off it first (`cloudburrow cloud move <instance> --to local`, or Move back to this
machine), or delete the VM and the instance's data together: `cloudburrow cloud delete --name
<vm> --with-instance-data`, or Compute capacity's **Delete VM and this instance's data** (type the
VM's name). That stops the instance, forgets that it ran on the VM, then deletes the VM; the
instance starts afresh on this machine at its next `cloudburrow up`.

Disconnecting a cloud that still has a VM is refused: without its credentials CloudBurrow could
no longer stop or delete it. Delete first.

If you ever need to clean up by hand: on AWS, search the EC2 and VPC consoles for the tag
`cloudburrow-instance`; on Azure, delete the resource group `cloudburrow-<name>`.

## Security model

- **You sign in, on your cloud's own page.** CloudBurrow never sees a password. It never creates
  cloud accounts, users or access keys.
- **Credentials stay on your machine, in the OS keychain**: the macOS Keychain (through
  `/usr/bin/security`, the secret on its standard input, not its command line) or the Secret
  Service (GNOME Keyring, KWallet) on Linux, through the pure-Go
  [go-keyring](https://github.com/zalando/go-keyring), so the Linux CLI stays static. They are
  held per connection, never written to a file in plain text, never logged, and never returned by
  the console's API. **Disconnect** deletes them.
  - AWS IAM Identity Center: the Identity Center token and its refresh token, and short-lived role
    credentials, renewed as they expire.
  - AWS access key: the key you pasted.
  - Azure: MSAL's token cache for your account.
- **What is on disk**: `<state dir>/byoc/byoc.json` (owner-only) holds each connection's cloud,
  account ID and name, and each VM's region, size, address, host key and resource IDs. No secret.
- **SSH**: CloudBurrow makes an ed25519 key on your machine; the private half goes to the
  keychain and never leaves the machine, only the public half goes to the VM. It also makes the
  VM's **host key** locally and installs it through cloud-init, so the first connection is
  verified, not trusted on first use. The host key's private half is in the VM's user data,
  which anyone in your account allowed to read instance attributes can read; that is the
  cloud's normal boundary.
- **VM-to-VM moves** use a key made on one VM for that move alone, scoped to a forced command
  that runs the move's pending copy once, expiring by itself, and removed with the move's
  firewall rule when the move ends (see [Move](#4-move-an-instance)). No long-lived trust is
  left between the VMs, and no cloud credential or key of yours goes to either.
- **No inbound access on AWS.** In Session Manager mode the VM's agent connects out to AWS, and
  CloudBurrow's tunnel is a listener on `127.0.0.1` of your machine: each connection to it is a
  stream over a Session Manager session (`StartSession` with `AWS-StartPortForwardingSession` to
  port 22, its WebSocket signed with your credentials), and the system `ssh` signs in through it
  against the pinned host key, as over SSH. Session Manager's own logging and IAM controls apply.
- **SSH from your address only, elsewhere.** On Azure, and on AWS with `--connect ssh`, your
  public address is read from `https://checkip.amazonaws.com`. When it changes (another
  network, a new lease), CloudBurrow moves the firewall's rule to the new address before the next
  connection or reconnection, and every three minutes while the instance runs; the old address
  is removed. **Allow my address** and `cloudburrow cloud allow-my-ip` do it at once. No service
  is opened to the internet.
- **Least privilege.** The permission check lists exactly what CloudBurrow calls:
  - AWS, through IAM `SimulatePrincipalPolicy` on your role or user: `ec2:DescribeRegions`,
    `DescribeImages`, `CreateVpc`, `CreateSubnet`, `CreateInternetGateway`,
    `AttachInternetGateway`, `CreateRouteTable`, `CreateRoute`, `AssociateRouteTable`,
    `CreateSecurityGroup`, `AuthorizeSecurityGroupIngress`, `RevokeSecurityGroupIngress`,
    `RunInstances`, `CreateTags`,
    `DescribeInstances`, `DescribeVpcs`, `DescribeSubnets`, `DescribeSecurityGroups`,
    `DescribeInternetGateways`, `DescribeRouteTables`, `DescribeVolumes`, `StartInstances`,
    `StopInstances`, `ModifyInstanceAttribute`, `TerminateInstances`, `DeleteVolume`,
    `DeleteSecurityGroup`, `DisassociateRouteTable`, `DeleteRouteTable`, `DeleteSubnet`,
    `DetachInternetGateway`, `DeleteInternetGateway`, `DeleteVpc`, and `pricing:GetProducts`;
    for Session Manager, `iam:CreateRole`, `TagRole`, `GetRole`, `AttachRolePolicy`,
    `DetachRolePolicy`, `DeleteRole`, `CreateInstanceProfile`, `TagInstanceProfile`,
    `GetInstanceProfile`, `AddRoleToInstanceProfile`, `RemoveRoleFromInstanceProfile`,
    `DeleteInstanceProfile`, `PassRole`, and `ssm:DescribeInstanceInformation`, `StartSession`,
    `TerminateSession`; and for the check itself, `iam:SimulatePrincipalPolicy`.
  - Azure, through *Permissions - List* on the subscription: resource groups
    (write, read, delete, and `resourceGroups/resources/read`), `subscriptions/resources/read`
    (to find what is tagged) and `subscriptions/locations/read`, virtual networks (write, delete,
    `subnets/join/action`), network security groups (write, read, delete, `join/action`), public
    IP addresses (write, read, delete, `join/action`), network interfaces (write, delete,
    `join/action`), virtual machines (write, read, delete, `start/action`, `deallocate/action`),
    `disks/delete`, role assignments (write for auto-stop, read and delete to remove it with the
    VM), and for the check itself `Microsoft.Authorization/permissions/read`. The `join/action`
    ones are Azure's [linked access checks](https://learn.microsoft.com/en-us/azure/virtual-network/virtual-network-network-interface#permissions):
    a network interface that refers to the subnet, the address and the firewall, and a VM that
    refers to the network interface, are refused without them.
  - These lists are the shipped policy and role ([above](#1-connect-a-cloud)), and the tests run
    every call CloudBurrow makes as an identity holding exactly them (below).
- **Nothing is sent to Google Cloud.** The cloud calls go only to the cloud you connected.

## How it is tested

Tests never sign in to AWS or Azure, never read `~/.aws`, `~/.azure` or a real keychain, and
never reach a real endpoint:

- `internal/byoc/awsprov/awsfake` and `internal/byoc/azureprov/azurefake` are local HTTP fakes
  implementing only the calls CloudBurrow makes, their request and response shapes recorded from
  each cloud's API reference (EC2 Query XML, IAM/STS query XML, the Pricing API's JSON, the SSO
  OIDC and portal APIs, Systems Manager's JSON API and the Session Manager data channel's
  WebSocket, with a stand-in SSM agent; Microsoft Entra's token endpoint for MSAL, Azure
  Resource Manager and the Retail Prices API), with failure injection: a denied action, a quota
  error, an expired device code, a revoked token, a resource Delete cannot remove, an agent that
  is not connected.
- **The shipped policy and role are enough, and no more than the check asks for.**
  `TestPolicyDocumentIsEnough` and `TestRoleDefinitionIsEnough` grant the fakes' caller exactly
  the document's actions (`GrantOnly`: anything else is refused as the cloud refuses it, including
  EC2's tag-on-create and `iam:PassRole` checks and Azure's linked access checks on what a write
  refers to), then run the permission check (nothing missing), connect, regions, prices, create
  (on AWS in both connection modes, with the Session Manager role, profile and tunnel; on Azure
  with auto-stop's role assignment), stop, start, resize, the firewall following the user's
  address, a VM-to-VM move's rule, the resource list and delete, with nothing refused and nothing
  left. `TestPolicyDocumentIsTheChecksList` and `TestRoleDefinitionIsTheChecksList` check that
  each document grants exactly the check's list (no wildcard, each action once) and that the
  IAM actions are limited to CloudBurrow's own role, whose name the fake's role falls within;
  `TestCheckNamesPassRole` and `TestCheckNamesALinkedAccessAction` that a grant without one of
  those implied actions is named by the check before anything is made. Writing them found nine
  Azure actions the earlier list lacked (the three `join/action`s, the resource and location
  reads, the public address read and the role assignment read and delete), which a user with
  exactly that list would have hit at Create, Status or Delete.
- `internal/byoc/awsprov/ssmtunnel`'s tests check the data channel's framing, acknowledgements,
  resending of lost frames, multiplexing, the basic mode of agents before 3.0.196.0, and a
  session ended by the agent.
- With the stand-in remote host (`scripts/remote-compute-standin.sh`), the system `ssh` signs in
  to it through the Session Manager tunnel to awsfake's agent, and auto-stop changed after create
  is checked in the host's file (`go test ./internal/remotecompute -run 'SessionManager|Provisioned'`).
- Unit and integration tests drive the official SDKs (AWS SDK for Go v2, the Azure SDK for Go)
  against them: sign-in, credential refresh, the permission check, prices, create with rollback,
  resize, start, stop, delete and its check (`go test ./internal/byoc/... ./cmd/cloudburrow -run Cloud`).
- Browser tests drive the whole console flow against the fakes, with WCAG and keyboard subtests
  (`go test -tags browser ./test/browser -run Byoc`). `TestByocMoveAnInstanceOntoTheVM` checks
  Move: the dialog, the progress, a rolled-back failure in an alert, a stopped VM's reason.
- `TestByocChangeVMAndResumeAnInterruptedMove` checks Change VM (the GPU stop of the slider, the
  plan with the price difference, the progress) and an interrupted move's Resume and Roll back.
- **The first-run walk-through**, `TestByocFirstRunWalkThrough`, is the whole no-DevOps flow in
  the browser on a real instance whose clouds are the fakes (`test/tools/byocfakes` serves them
  in a process of its own and writes the file `CLOUDBURROW_BYOC_FAKES` names, every endpoint on
  127.0.0.1) and whose VMs boot as two stand-ins: connect AWS (IAM Identity Center's device
  sign-in) and Azure (Microsoft's sign-in), create a VM in each, move the instance onto the AWS
  VM, deploy a Cloud Run service from the console there, move the instance from AWS to Azure
  (the revision comes back on the Azure VM's node), scale, stop and start the Azure VM, move it
  back to this machine, and delete both VMs, nothing left in either cloud, with WCAG and keyboard
  subtests; on the way it checks that the Azure VM, while the instance runs on it, cannot be
  deleted (the API's 409, the page's typed *Delete VM and this instance's data*, cancelled).
  `CLOUDBURROW_BYOC_FAKES` is refused unless every endpoint is a loopback address, and
  keeps the fakes' credentials in a directory, never the keychain. It is four tests, each on an
  instance of its own, so that none runs past a CI part's 15 minutes
  ([ci.md](ci.md#no-job-over-15-minutes)). `TestByocFirstRunWalkThrough` connects, creates, moves
  onto the AWS VM, deploys, moves back and deletes. `TestByocWalkThroughMovesAcrossClouds` moves
  onto the AWS VM and from it to the Azure VM; `TestByocWalkThroughCarriesAServiceAcrossClouds`
  does the same with a Cloud Run service deployed on the AWS VM first, which comes back on the
  Azure VM. `TestByocWalkThroughOnTheAzureVM` scales,
  stops and starts the Azure VM the instance runs on, and checks that it cannot be deleted, with
  the WCAG and keyboard subtests, then moves back and deletes both VMs.
- **GPUs** (round 8): `internal/cluster`'s `TestDetectGPUs2209`, `TestSetupGPU2209` and its
  failures check the detection, the node's mount, the toolkit script, the labels and the device
  plugin against a scripted Docker and kubectl; `internal/remotecompute`'s
  `TestCarryGivesANodeTheTargetsGPUs2209` a move's mount; `internal/modelgarden`'s
  `TestDeployOnTheClustersNVIDIAGPU2209` and `TestCPUWhenTheGPUCannotServe2209` the CUDA
  images, arguments, GPU requests and every fallback to CPU; `internal/adapter/run`'s
  `TestRunGPURules2209` Cloud Run's rules. On the stand-in, whose node advertises a GPU the way
  Kubernetes documents for an extended resource, `TestRemoteComputeServesACloudRunGPUService2209`
  (compat) deploys and invokes a GPU service and checks its pod's `nvidia.com/gpu`, and
  `TestRemoteComputeConsoleGPUs2209` (browser) the Compute card's row.
- CI runs the stand-in tests and the walk-through in the compat job's `remotehosts` shard
  (`scripts/remote-compute-shard.sh`, [ci.md](ci.md#the-remotehosts-shard), #2259).
- Moves are tested for real against the stand-ins: `TestStandInInterruptedMoveResumes` cuts a
  carry off half way, resumes it with the data whole, and rolls a second one back from its
  journal alone; `TestStandInMoveBetweenTwoHosts` carries from this machine to one host, to a
  second, and back.
- A move is tested for real against the Docker-in-Docker sshd stand-in
  ([remote-compute.md](remote-compute.md#tests)): `TestStandInMoveRoundTripKeepsData` carries a
  container with a labelled volume, an anonymous volume, a bind mount, a fixed address and a
  published port to the stand-in and back, and a refused carry that rolls back; and an instance
  (Storage, BigQuery, Dataform) with a ConfigMap and a Cloud Storage object was moved with
  `cloudburrow cloud move <instance> --to ssh://` and both were read back from it on the host.

## Test it on your account

The flows above have run against the local fakes only; this checklist is the first run on your
own AWS account and Azure subscription. It costs a few dollars (Small VMs for about an hour;
skip the GPU step to stay under a dollar). Start an instance first (`cloudburrow up --name lab`),
open its console, and keep a terminal on `cloudburrow cloud status --name lab`.

| # | Click | What it should show |
|---|---|---|
| 1 | **Settings > Compute**, enter the admin token (`cat <state>/lab/admin-token`) | Two cards, *Connect AWS* and *Connect Azure*; Create VM disabled. |
| 2 | *Connect AWS*: your IAM Identity Center start URL and its region, **Sign in** | A code on the page and AWS's sign-in page in your browser showing the same code; after you approve, a list of your accounts and roles. Pick one: the connection appears as `aws-<account>`. Without Identity Center, use **Use an access key instead**. |
| 3 | *Connect Azure*: **Sign in** | Microsoft's sign-in page in your browser; after it, your subscriptions. Pick one: `azure-<subscription>` appears. |
| 4 | **Create VM**, connection `aws-…`, keep the closest region, **Small**, auto-stop 1 hour | The permission check says *Every permission CloudBurrow needs is granted.* (or names what is missing, and why, in plain words); the hourly and monthly price from AWS's Price List, before Create. |
| 5 | **Create** | Progress: permissions, address, key, network, firewall, VM, disk, boot (cloud-init installs Docker and kind; 3 to 6 minutes), then *The VM is ready … Move it to the VM*. In AWS's console: one VPC, subnet, security group with **no inbound rule** (Session Manager), one instance and volume, all tagged `cloudburrow-instance=lab`. |
| 6 | **Compute capacity**: on the VM's card, **Move instance here**, **Move** | Steps stop, connect, stop, image, volume (bytes copied), carried, start, verify, cleanup, done; the console restarts once (enter the new admin token). *Runs on: VM lab*. `cloudburrow status --name lab` names the VM. |
| 7 | **Cloud Run > Deploy container**: image `ghcr.io/knative/helloworld-go:latest`, Allow public access, **Create** | The service turns ready; its URL answers through this machine as before the move. |
| 8 | **Create VM** on `azure-…`, name `lab-az`, Small; then **Move instance here** on its card | A second VM in Azure (resource group, VNet, NSG with SSH from **your** address only, public IP, NIC, VM, disk); the move goes from AWS to Azure; *Runs on: VM lab-az*; the service still answers. |
| 9 | On `lab-az`: the size slider to Medium, **Resize** | The slider shows Medium's price and *+$…/hour*; the machine type becomes `Standard_D16s_v5`; the instance reconnects. |
| 10 | On `lab-az`: **Stop**, then **Start** | *Stopped* (Azure deallocates: compute billing stops), then *Running*; the instance reconnects; the service answers. |
| 11 | Change networks (a phone hotspot), wait 3 minutes | The NSG's SSH rule moves to the new address (*Connection: SSH from …* changes); the instance reconnects. |
| 12 | (Optional, GPU quota needed) the slider to **GPU**, **Change VM** | A dialog with the plan (`lab-az-gpu`, move, delete `lab-az`) and the price difference; then a new GPU VM, the move, and `lab-az` deleted. |
| 13 | Interrupt a move: start **Move back to this machine**, and during *volume* stop the move's process (`kill <pid>` of `cloudburrow cloud move`) | *The move … was interrupted* with **Resume move** and **Roll back move**; **Resume move** finishes it: *Runs on: This machine's Docker*. |
| 14 | (Do this before row 13, while the instance runs on `lab-az`.) **Delete** on `lab-az` | The button reads **Delete VM and this instance's data**, with the reason beside it; its dialog asks for the VM's name. Cancel it. |
| 15 | **Delete** each VM (type its name) | Progress ends *Nothing tagged cloudburrow-instance=… is left*; in each cloud's console nothing tagged is left; Settings > Compute: **Disconnect** removes the keychain items. |
| 16 | (Optional, an account with limited rights) **Permissions CloudBurrow needs** on each Connect card: **Download**, apply it as its steps say, then repeat rows 4 to 15 signed in as that account | The dialog lists the actions with why; after it is applied, Create VM's check says *Every permission CloudBurrow needs is granted.*, and every row behaves as above with nothing refused. A refusal names the action: report it. |
| 17 | (Do this while the instance runs on a VM, before row 13.) **Dataproc > Clusters > Create cluster**, single node, image 2.2, **Create**; then **Submit job** (Spark, `org.apache.spark.examples.SparkPi`, jar `file:///usr/lib/spark/examples/jars/spark-examples.jar`); then **Batches > Create** a PySpark batch and its **View Spark UI**; finally **Delete** the cluster | The cluster turns *Running* (its containers on the VM: `cloudburrow cloud status` lists them); the job's output says *Pi is roughly 3.14*; its Spark UI and the cluster's Web interfaces open through this machine; the batch's Spark UI lists its jobs; Instance > Compute's *Paths of this machine on the host* counts the cluster's volumes, and after Delete they are gone from it (`docker volume ls` on the VM shows no `cb-mount-lab-…` volume of the cluster). UNVERIFIED (re-read 2026-12-02: needs a real VM): the stand-in tests run these mounts with busybox in place of the Spark images; no real cluster has run on a VM yet. |

| 18 | (GPU quota needed, while the instance runs on a GPU VM) **Instance > Compute**; then **Model Garden**, deploy `bartowski/SmolLM2-135M-Instruct-GGUF` with Accelerator type *NVIDIA GPU in the cluster*; then deploy a Cloud Run service with `gcloud run deploy gpu --image ghcr.io/knative/helloworld-go:latest --gpu 1 --gpu-type nvidia-l4 --cpu 4 --memory 16Gi --no-cpu-throttling --max-instances 1` | *GPUs in the cluster: 1 × NVIDIA L4, schedulable as nvidia.com/gpu* (on Azure, a Tesla T4); the endpoint's deployed model reads *NVIDIA L4 (CUDA) in the cluster* and answers a chat; the service turns ready (`kubectl describe node` on the VM shows its pod holding `nvidia.com/gpu: 1`). UNVERIFIED (re-read 2026-12-02): never run on a real GPU. |

Report each row that differs (a message, a step that took much longer, something left in a
cloud) on #2209.
