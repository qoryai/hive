# Changelog

The changes to Hive that no release contains yet, in the shape of
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## [Unreleased]

### Added

- A release publishes the image to `ghcr.io/qoryai/hive`, tagged `X.Y.Z`, `X.Y` and
  `latest`, for linux/amd64 and linux/arm64, and a GitHub release.
- The Kubernetes adapter, `qory-machines-kubernetes`, makes one pod for each run, with a
  Secret for its start data. It works in the cluster that Hive runs in, or in another one
  with a kubeconfig. Each pod tests that its network reaches the gateway and nothing else,
  and starts no run otherwise. The next watch after the end of a run deletes the pod and
  frees its place in the pool. The image contains the adapter at
  `/usr/local/bin/qory-machines-kubernetes`. The README section "The Kubernetes adapter"
  lists its settings, the rights of Hive and what the network must block.
- The swap unit, `qory-machine-swap.service`, turns on a 4 GiB swap file at boot on each
  machine, so a build that uses more memory than the machine has keeps running.
- The provisioner's settings file takes `prebuild_image`, the prebuild image of the node
  pool's machines pinned by its digest, and each claim sends it, so Qory Apiary rebuilds
  a target's image when the prebuild image changes.
- A machine gets images and the runtime from the registry through the gateway. When the
  machine image contains `/etc/qory/run-code-lines`, the start script, `qory-machine-start`,
  writes a newline and the file's lines (`registry`, `apiary` and `runtimes`) after the
  run code in the run code file, so `qory run` reads them. Without the file, the run code
  file is the run code alone. The script fails on every file that `qory run` would refuse,
  with one line that starts with the fix and shows no line of the file, and powers the
  machine off. The start data has no new member. Deploy: write
  `/etc/qory/run-code-lines` when you build the machine image.
- The provisioner sends the machine adapter's offers in every claim, and passes the
  claim's `machine_spec` unchanged to `make`. The offers come from the answer of
  `check`, and the provisioner claims nothing before a `check` that succeeds. The answer
  of `make` contains `machine_type`, which the provisioner keeps in the journal and
  sends in each `dispatched` of the dispatch, also in the repeats of each watch and
  after a restart. A machine found by its dispatch id after a restart has no type,
  because the answer of `list` contains none. The provisioner releases a claim with no
  `machine_spec`, with the reason "the machine was not made: the claim has no machine
  spec, so the provisioner cannot choose a machine".
- The AWS EC2 adapter chooses the instance type by the machine spec, from the types
  that AWS offers. `check` and `make` read the instance types of the region, the types
  that the zone of `subnet_id` offers, and the types' on-demand Linux prices, and use
  only the types that the zone offers on demand and that run the architecture of
  `image_id`. The answer of `check` contains the offers that no other offer covers,
  because Qory Apiary uses offers only to test whether any offer fits, each with a
  disk of 16384 GiB. vCPUs above 1024 and memory above 8388608 MiB are cut to those
  values, and at most 64 offers remain. `make` starts the first type that fits: the
  fewest vCPUs, then the least memory, then the lowest price, then the name, with a
  type that has no price after the priced types of its size. For a spec with
  `virtualization` on a type that is not bare metal, it turns on nested virtualization
  with `CpuOptions`. The root volume is gp3, encrypted and deleted with the machine,
  and its size is the larger of `disk_gib` and the size of the image's root volume.
  When EC2 has no capacity for a type in the subnet's zone, `make` tries the next type
  that fits, at most 8 types, and then returns the last error. The answer of `make`
  contains the type it started.
- The AWS EC2 adapter reads the prices with `pricing:GetProducts` of the AWS Price
  List Query API at `api.pricing.us-east-1.amazonaws.com`, for virtual and bare
  metal types, with a time limit of 20 seconds. When the lookup fails, `check` and
  `make` log one line and go on with the cached prices, or none, and the adapter tries
  no lookup for 1 hour.
- The AWS EC2 adapter keeps the instance types, the types of each zone, and the prices
  in `qory-machines-aws-ec2/<region>.json` in the folder of Go's `os.UserCacheDir`:
  `$XDG_CACHE_HOME`, or else `$HOME/.cache`. Each part is read again from AWS after 24
  hours, and the types also when the zone offers a type that the file lacks. A failed
  read uses the part in the file, with one log line. When the folder cannot be
  written, the adapter logs one line and reads from AWS on every call.
- The machine's start script writes the steps of the machine's start to
  `/var/lib/qory-machine/steps.jsonl` just before it runs `qory run`: one JSON object
  per line with the step's name and its start and end in UTC to the millisecond, for
  boot, read start data, set firewall, start Docker and write run code. The file
  contains no value of the start data. The script passes the file to `qory run` with
  `--machine-steps-file`. A failed write does not stop the script, and `qory run` then
  starts without the flag.
- The start-data unit for EC2: `qory-machine-data-aws-ec2.service` and its script
  `qory-machine-data-aws-ec2`. It runs before `qory-machine.service`, reads the EC2 user
  data with IMDSv2, and writes it to `/run/qory-machine-start/start-data`. It fails
  when the folder path is a link, is not a folder, or is a folder that another user
  owns, and when a path exists at `start-data` before the write. When it fails, it
  powers the machine off. The provisioner image contains both files in
  `/usr/share/qory-provisioner/machine/`.
- The provisioner tells Qory Apiary how each machine's removal went, with the signed
  `POST /v1/dispatches/<id>/machine-end`. After each delete it sends `deleting` or
  `gone`, and `delete_failed` when the delete fails. It sends `deleting` or
  `delete_failed` once per change, and `gone` once the machine adapter reports that the
  machine no longer exists. After a signed 400, 403 or 404, the provisioner sends no
  more `machine-end` for that dispatch, and its deletes go on.
- The provisioner keeps checking a machine after its delete. Every 60 seconds it sends
  the delete again, also after a failed delete, until the machine adapter returns gone.
- The journal of live dispatches has two more phases: `deleting`, for a machine whose
  delete has not returned gone, and `ended`, for a dispatch whose post of `gone` is
  pending. An `ended` line has `-` for the machine id when the dispatch never had a
  listed machine.
- The licence: `LICENSE`, the Apache License, Version 2.0; `NOTICE`; and
  `TRADEMARKS.md`, with the rules for using the name Qory.
- The machine's start script, `qory-machine-start`, prints one line to standard error at
  each stage, with the time in UTC, such as
  `qory-machine-start: 2026-10-30T14:02:13Z engine started`. It prints start data read,
  firewall set, engine started and run code written as each of those stages ends, and
  qory run started just before it runs `qory run`. No line contains a value of the start
  data. A line that cannot be written does not stop the script.
- When the machine adapter cannot make a machine, the provisioner releases the dispatch.
  When the release returns 204 or 409 lease_expired, the provisioner then uploads the
  adapter's error as the dispatch's machine log, which instance admins read. After any
  other answer, such as 409 machine_exists, 410 gone or a failed request, a machine may
  exist, so the provisioner uploads no error and keeps the machine log for that
  machine's console text. A text that contains the run code, the start data, a run key
  or an access key secret is replaced by a fixed text. The release reason stays the
  fixed text for each kind of failure.
- The AWS EC2 adapter sets the root volume's performance from three optional members
  of `aws-ec2.json`: `root_volume_initialization_rate`, default 300 MiB/s, 0 or 100 to
  300, where 0 turns it off; `root_volume_throughput`, default 500 MiB/s, 125 to 2000
  and at most the IOPS / 4; and `root_volume_iops`, default 6000, 3000 to 80000. On a
  root volume smaller than 12 GiB, the default IOPS are 500 per GiB, at least 3000.
  `check` and `make` fail with the kind `defect` when a value set in `aws-ec2.json` is
  above what gp3 allows for the root volume: 500 IOPS per GiB, and 1 MiB/s per 4 IOPS.
  When EC2 refuses a launch with the rate, `make` sends it once more without the rate,
  with the client token followed by `.no-init-rate`, and logs one line. If machines
  start and then terminate when many start at once, lower the rate or set it to 0.
- After the steps file, the machine's start script starts a background job that waits
  up to 3 minutes for the boot to finish, then prints the output of
  `systemd-analyze critical-chain` with the engine hook's unit to the console, with a
  time limit of 5 seconds. `qory run` does not wait for the job. When a tool is
  missing, the boot does not finish in time, or a command fails, the job prints
  nothing.

### Changed

- The start script, `qory-machine-start`, no longer sets up or starts Docker. It runs
  the engine hook, `/usr/local/libexec/qory/qory-machine-engine`, with `name`, then
  `unit`, then `prepare` with the engine proxy password on stdin, then `start`, and
  `log` after a failed `start`. Hive ships the hook for Docker,
  `qory-machine-engine-docker`, which prints the unit `docker.service`, writes
  `/etc/docker/daemon.json` and `/etc/docker/certs.d` and starts `docker.service`, and
  its drop-in, `qory-machine-engine-docker.conf`, which has `Before=docker.service`.
  `qory-machine.service` no longer has that line. The step keeps the name
  `start Docker`. The script runs the hook only when the hook is a regular file, and
  the hook and each folder above it are owned by root, are not links, and no group or
  other user can write them; otherwise the machine powers off.
  When the engine fails to start, the failure line is "Read the engine's log lines
  above this line in the machine log for the cause.
  /usr/local/libexec/qory/qory-machine-engine start failed." Deploy: a machine image
  needs the engine hook, its drop-in and the start script from one hive revision.
  Install `qory-machine-engine-docker` as `/usr/local/libexec/qory/qory-machine-engine`,
  mode 0755, and `qory-machine-engine-docker.conf` as
  `/etc/systemd/system/qory-machine.service.d/engine.conf`, mode 0644.
- The start script, `qory-machine-start`, no longer has the EC2 metadata addresses. It
  drops every packet to the addresses in `/run/qory-machine-start/blocked-addresses`,
  which the vendor's start-data unit writes beside `start-data`: one IPv4 or IPv6
  address per line, at most 16 lines. The start-data unit for EC2 writes
  `169.254.169.254` and `fd00:ec2::254`. A missing or empty file, a line that is not an
  address or more than 16 lines fails the start, and the machine powers off. A machine
  image needs both scripts, `qory-machine-start` and the start-data unit's script, from
  the same hive revision.
- A machine's lifetime may be 15 to 10080 minutes, up from 1470. A machine that `serve`
  took back stays listed for up to 10095 minutes (the lifetime 10080 plus 15) while
  sending `dispatched` keeps failing, up from 1485 minutes; the machine still powers off
  at the lifetime in its start data.
- A listed machine with no journal entry, whose `dispatch_id` has the shape of a
  dispatch id, gets `dispatched`, with no machine type, before any delete, so a
  provisioner whose journal was lost, or a new provisioner after a key rotation, keeps
  the machines that still run a dispatch. On 204, the provisioner adds the machine to
  the journal in the phase `dispatched`, with the lifetime 10080 minutes, logs "took back
  the machine for its dispatch", and then acts on it as on any other dispatched machine.
  On `410 gone`, `409 lease_expired` or a signed `403 forbidden`, it cleans up the
  machine. After any other failure, it keeps the machine and sends `dispatched` again at
  the next watch, until the machine has run longer than 10095 minutes (the lifetime 10080
  plus 15) by its start time in the list; then it cleans up the machine. A stopped or
  deleting machine gets no `dispatched`. Of the machines with one dispatch id, a machine
  that is not deleting gets `dispatched` before a deleting machine gets an entry. The
  provisioner logs "found a machine with no journal entry" once for a dispatch id, at
  the first of the watches in a row that find the dispatch id with no entry.
- `aws-ec2.json` has no `sizes`, and no list of instance types. Before, `sizes` set
  each size name of a make request, such as `standard`, to an instance type, and the
  provisioner made the size `standard` for a claim with no machine type. A file with
  `sizes` or `instance_types` fails with the error `Remove every member other than
  subnet_id, security_group_id, image_id, tags, root_volume_initialization_rate,
  root_volume_throughput and root_volume_iops from aws-ec2.json.`
- `check` of the AWS EC2 adapter fails with the kind `defect` when the subnet's zone
  offers no on-demand instance type for the image's architecture. It sends at most two
  `RunInstances` dry runs: one for the first type that `make` would start, and one
  with `CpuOptions` for the first type that needs them.
- The error of `InsufficientInstanceCapacity` starts with "Wait, or set subnet_id in
  aws-ec2.json to a subnet in another zone". Before, it started with "Wait, or map the
  size to another instance type in aws-ec2.json".
- A line of the journal of live dispatches has a fifth field, the machine type, or `-`
  for none: "dispatch_id phase machine_id max_lifetime_minutes machine_type". `serve`
  reads a line of four fields, which an earlier version wrote, as an entry with no
  machine type.
- The start script, `qory-machine-start`, reads the start data from the file
  `/run/qory-machine-start/start-data`, which a start-data unit for the machine's vendor
  writes, and deletes the file after the read. The script fails when the folder path is
  a link, is not a folder, or is a folder that another user owns. It fails on a symbolic
  link, on a file that is not a regular file, and on a file that root does not own, and
  treats an empty file as missing. The header of `qory-machine.service` and the README
  section "The machine image" describe how to write the file. Before, the script read
  `machine: aws-ec2` from `/home/qory/.config/qory/forager.yaml` and fetched the EC2
  user data itself, and the image needed curl and sed for the script. The lines about
  `forager.yaml` are gone. The two lines about the token and user data requests moved to
  the EC2 unit with the same words. In two lines, "The user data" now reads "The start
  data".
- A dispatch keeps its journal entry until the machine adapter returns gone. Before,
  the entry left when the adapter accepted the delete. A delete that keeps failing
  keeps its entry while the provisioner retries it.
- Each `machine-end` post has one try. After the first failed post in a watch, that
  watch sends no more `machine-end`, and its deletes and `dispatched` go on. So a Qory
  Apiary with no `machine-end` route costs one failed post per watch.
- When the post of `gone` fails or waits for the next watch, the machine's entry stays
  in the phase `ended` until Qory Apiary accepts `gone` with the signed 204, or
  returns a signed 400, 403 or 404. Any other signed 2xx counts as a failure. The
  provisioner sends `gone` again 1 minute after the first failure, and each later
  failure doubles the wait, up to 1 hour. A restart starts the waits again.
- A post of `deleting` or `delete_failed` that keeps failing stops 24 hours after its
  first failure. The provisioner logs an error, and a later state goes out as usual.
- A machine that is deleting, or that is still not listed 5 minutes after its make, gets
  a delete, and `gone` is posted for it. Before, the provisioner removed its entry with
  no delete.
- A listed machine that the provisioner cleans up, with no journal entry and a
  `dispatch_id` in the shape of a dispatch id, gets a journal entry, and `machine-end`
  as any other machine does, also when the list shows it as deleting. A deleting machine
  gets no read of its log. When the journal cannot be written, the machine gets one
  delete and then one `machine-end`: `gone`, `deleting` or `delete_failed`, as the
  delete returned. Until the delete returns gone, each watch deletes the machine again
  with no read of its log, also once the list leaves it out. A `gone` that is not
  accepted is sent again with the waits of an `ended` entry, until Qory Apiary accepts
  it or returns a signed 400, 403 or 404. The provisioner keeps that machine and that
  `gone` in memory only, so a restart loses them, and Qory Apiary then frees the slot by
  its time limit. A deleting machine whose `dispatch_id` does not have the shape of a
  dispatch id is left as it is.
- For 5 minutes after Qory Apiary accepts `gone` for a dispatch, a listed machine with
  its dispatch id is not taken for a stray, because a vendor's list can still show a
  machine whose delete returned gone.
- A release of a claimed dispatch removes the journal entry only when it returns 204.
  After `409 machine_exists`, `410 gone`, `409 lease_expired` or a failed request, the
  entry stays in the phase `claimed`, both after a make that failed and after a restart.
  The watch adopts a machine listed with its dispatch id. When a list that arrives after
  the lifetime and 15 minutes from the claim has no machine with the dispatch id, the
  dispatch gets `gone` with no delete. A failed list leads to no `gone`. Until Qory
  Apiary accepts `gone`, the entry stays in the phase `ended`.
- The README describes Hive as vendor-agnostic: Hive reaches each hosting vendor through
  that vendor's machine adapter, by `contracts/machines/v1` of qoryai/integrations, and
  this repository contains the adapters for AWS EC2 and for Kubernetes. It adds the
  settings of the provisioner, how the provisioner runs the machine adapter, and the
  region and credentials of the AWS EC2 adapter. It moves the settings and the instance
  role policy of the AWS EC2 adapter into one section about that adapter. Before, the
  README was titled `qory-provisioner` and described the EC2 adapter beside the
  provisioner.
- `qory-machine.service` sends standard error to the console as well as the journal
  (`StandardError=journal+console`). The start script sets `QORY_STATUS_FD=3` for qory
  run, with descriptor 3 on that standard error, and sends qory run's stdout and stderr
  to the journal only. So the machine log, which is the vendor's console text, contains
  the start script's lines and qory run's status and error lines, and the output of the
  agent, the setup and the build of the environment image stays in the journal. Before,
  the start script's lines and all of qory run's output reached the journal only.
- The line that the start script prints when `qory run` exits with an error points to
  the machine log. Before, it read "Read the lines of qory run in the journal of
  qory-machine.service for the cause", and that journal is gone once the machine is
  deleted. After, it reads "Read the status lines of qory run above this line in the
  machine log for the cause".
- When the engine fails to start, the start script prints the last 20 lines of the
  engine's log from the engine hook before its failure line, so the machine log
  contains them. For Docker, they are the last 20 lines of the journal of
  `docker.service` from this boot. In those lines, the engine proxy password is
  replaced by `[hidden]`, and a line that contains `qak_`, `qrk_` or `qecr_` is left
  out. Before, the failure line read "Read the journal of docker.service for the
  cause", and that journal is gone once the machine is deleted. After, it reads "Read
  the engine's log lines above this line in the machine log for the cause.
  /usr/local/libexec/qory/qory-machine-engine start failed."
- The documents of `make` and `list` between the provisioner and the machine adapter
  have the member `dispatch_id` where they had `key`, as in `contracts/machines/v1` of
  qoryai/integrations. The AWS EC2 adapter tags each machine and its volume with
  `qory:dispatch_id` where it tagged `qory:key`, finds a machine by that tag, and
  reserves that tag name in `tags`. The `aws:TagKeys` condition in the instance role
  policy lists `qory:dispatch_id` in place of `qory:key`. The adapter does not read
  the tag `qory:key`, so `list` leaves out a machine that has only that tag, with a
  warning, and `make` does not find it.
- The provisioner ignores a member of an answer or a refusal of Qory Apiary that
  `contracts/provisioner/v1` does not define, unless the document's `must_understand`
  lists it. Until this change, a claim answer with such a member was refused. A claim
  answer whose `must_understand` lists a pointer to a member that the provisioner does
  not read is unusable: the provisioner uses nothing in it and does not send the claim
  again. A refusal whose `must_understand` lists such a pointer is read by its status
  alone, as a refusal with no readable body is. A `409 lease_expired` that the
  provisioner cannot read changes nothing, and the next watch sends `dispatched` again.
  The machine adapter and the provisioner read the documents of `contracts/machines/v1`
  by the same rule. A request, an answer or an error document with a member that the
  contract does not define is read without it, unless its `must_understand` lists it.
  Until this change, such a member failed the document. When `must_understand` lists a
  pointer to a member that the reader does not define, the reader fails with kind
  `defect`. The writers still refuse a member that the contract does not define. The
  provisioner matches a member of a document of Qory Apiary by its exact name, so in a
  claim answer `Gateway_URL` never replaces `gateway_url`. The machine adapter and the
  provisioner match a member of a machines/v1 document by its exact name too: a member
  whose name differs in case is another member. This includes `must_understand`: a
  member `Must_Understand` neither lists a pointer nor replaces the list. Hive uses the
  revision of the `contracts` package of qoryai/integrations that reads members by exact
  case.

### Removed

- The provisioner's settings have no `max_machines`, and the provisioner claims a
  dispatch whatever the number of machines that exist. The pool's Machine limit in
  Qory Apiary is the only limit on how many machines exist at once. Before, a settings
  file without `max_machines` capped the provisioner at one machine. A settings file
  that has `max_machines` fails with the error `Remove the unknown members from the
  settings file: "max_machines".`
- `aws-ec2.json` has no `max_root_gib`. The disk of each machine comes only from the
  run's machine spec in Qory Apiary, and each offer of `check` has a disk of 16384
  GiB, the largest root volume that the adapter makes. A file that has `max_root_gib`
  fails with the error `Remove every member other than subnet_id, security_group_id,
  image_id, tags, root_volume_initialization_rate, root_volume_throughput and
  root_volume_iops from aws-ec2.json.`

### Fixed

- When the provisioner stops while a claim is open, it waits for the answer and releases
  the dispatch at once. Before, the run waited 10 minutes, until its lease ended. With an
  open claim, the stop takes up to 70 seconds. The README section "Stop the provisioner"
  states the time limit to set.
- The provisioner reads the machine log while the machine runs, and uploads the last
  read with text, so the log contains the end of the run. It uploads the log that it
  reads after the machine stopped only when the adapter marks that log `final`, or when
  no such read exists, because EC2 may return a stopped machine's log only from the boot.
  The EC2 adapter lists a stopping instance as stopped.
- The start unit waits 90 seconds after `qory run` exits before it powers the machine
  off. After a dispatch ends, the provisioner waits until the machine stops, at most 3
  minutes, before it uploads the machine log and deletes the machine, so the log shows
  the end of the run.
- A machine log that EC2 or the adapter cut is uploaded as truncated.
- An empty machine log is read again at the next 2 watches before the machine is deleted.
- When the upload of a machine log fails, the machine stays, and the next 2 watches
  upload the log again before the machine is deleted. Before, the provisioner deleted
  the machine after one failed upload, and the log was lost.
- The EC2 adapter reads the console again without `Latest` when the latest output is empty.
- Build with Go 1.27.5, which fixes these vulnerabilities in the standard library:
  - GO-2026-6859: an HTTP/1 server crash in `net/http`, from a race on `MaxBytesReader`
    headers.
  - GO-2026-7037: excessive allocations when `net/http`, `net/http/httputil` and
    `mime/multipart` parse media types.
  - GO-2026-7038: excessive memory use from unused errors when `encoding/json` decodes.
  - GO-2026-7039: small field names that keep large `Content-Disposition` headers in
    memory in `mime/multipart`.
  - GO-2026-7049: an HTTP/2 connection to an HTTPS proxy that `net/http` pools under the
    target's authority.
  - GO-2026-7051: excessive CPU use when `net/http` processes internationalized domain
    names.
  - GO-2026-7052: excessive CPU use when `ReverseProxy` in `net/http/httputil` forwards
    many trailers.
- Build with `golang.org/x/text` v0.45.0. It fixes GO-2026-5970, an
  infinite loop in `unicode/norm`, and GO-2026-6629, a panic in `secure/precis`;
  Hive imports neither package.
- `qory-machine.service` sets `SuccessAction=poweroff` and `FailureAction=poweroff` in
  `[Unit]`. In `[Service]`, systemd ignores both, so a machine whose start script was
  killed before its exit handler ran did not power off when the script ended.

### Upgrading

- Remove `max_machines` from the provisioner's settings file, and set the Machine
  limit of the node pool in Qory Apiary instead. With the key, `serve` exits with
  status 1.
- Remove `max_root_gib` from `aws-ec2.json`, and remove the `ec2:VolumeSize` condition
  from the `LaunchVolume` statement of the instance role's policy. With the condition,
  `make` fails with `UnauthorizedOperation` for a disk above its value.
- Remove `sizes` from `aws-ec2.json`. With it, `check` and `make` fail, and the error
  starts with the fix.
- Add `ec2:DescribeInstanceTypes`, `ec2:DescribeInstanceTypeOfferings` and
  `ec2:DescribeSubnets` to the `Describe` statement of the instance role policy, as
  the README section "Instance role policy" lists. Without them, `check` and `make`
  fail with an error that starts with "Give the instance role the EC2 rights that the
  EC2 machine adapter needs".
- Add the statement `ReadPrices`, `pricing:GetProducts` on `*`, to the instance role
  policy, and allow HTTPS to `api.pricing.us-east-1.amazonaws.com`. Without them, the
  adapter logs one line for each failed lookup, tries the next lookup 1 hour later,
  and in between orders the types of one size by name.
- Give the adapter a writable home folder, or set `XDG_CACHE_HOME`, so the cache file
  stays between calls. Without one, each `check` and `make` reads the instance types
  and prices from AWS.
- Run this version with a Qory Apiary that sends `machine_spec` in each claim. The
  provisioner releases each claim without one.
- In a machine image for EC2, install and enable `qory-machine-data-aws-ec2.service`
  and its script, as the README section "The machine image" lists. Without the unit,
  the start script prints "Install the start-data unit for this machine's vendor.
  /run/qory-machine-start/start-data does not exist or is empty." and powers the
  machine off.
- Build the machine image with a qory that writes its status and error lines to the
  descriptor in `QORY_STATUS_FD`. With an earlier qory, the console and the machine log
  contain no line of qory run, and qory run's errors are only in the machine's journal,
  which is deleted with the machine.
