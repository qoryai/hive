# Qory Hive

This repository is part of [Qory](https://github.com/qoryai/qory). Its README lists every part and how to install Qory.

Hive makes and deletes the machines of Qory Apiary's node pools. A node pool is a
group of machines in Qory Apiary, and one provisioner serves it. Hive is
vendor-agnostic: it reaches each hosting vendor only through that vendor's machine
adapter, a separate program that makes, lists, reads and deletes machines at one
vendor. Each machine adapter follows the machine adapter contract
[`contracts/machines/v1`](https://github.com/qoryai/integrations/tree/main/contracts/machines/v1)
of [qoryai/integrations](https://github.com/qoryai/integrations). This repository
contains two machine adapters: `qory-machines-aws-ec2` for AWS EC2 and
`qory-machines-kubernetes` for Kubernetes.

This repository builds three programs:

- `qory-provisioner`, the program of Hive. Its one command, `serve`, claims
  dispatches from Qory Apiary (a dispatch is one piece of work that runs on one new
  machine), makes one machine for each through the machine adapter, and deletes each
  machine once its dispatch ends. It runs until SIGTERM or SIGINT.
  `qory-provisioner serve -h` prints its flags.
- `qory-machines-aws-ec2`, the AWS EC2 adapter. See
  [The AWS EC2 adapter](#the-aws-ec2-adapter).
- `qory-machines-kubernetes`, the Kubernetes adapter. See
  [The Kubernetes adapter](#the-kubernetes-adapter).

## Settings of the provisioner

`serve` reads the settings file at `--settings`, by default
`/etc/qory-provisioner/settings.json`. It keeps the access key, the record of the
enrolment, the instance id and the journal of live dispatches in the state folder at
`--state-dir`, by default `/var/lib/qory-provisioner`. The enrolment is the step at the
first start that makes the access key and registers it with Qory Apiary as the key of
one node pool; see
[Enrol the access key](#enrol-the-access-key). The settings file is one JSON object:

```json
{
  "apiary_url": "https://apiary.example.com",
  "gateway_address": "10.0.1.5",
  "adapter": {
    "command": "/usr/local/bin/qory-machines-aws-ec2",
    "settings": "/etc/qory-provisioner/aws-ec2.json"
  },
  "enrolment_code_file": "/run/qory-enrolment/provisioner/code",
  "prebuild_image": "registry.example.com/qory/prebuild@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"
}
```

- `apiary_url`: the origin of Qory Apiary, with `https`. For a test, an `http` origin
  on `localhost`, `127.0.0.1` or `[::1]` also works. Required.
- `gateway_address`: the IPv4 or IPv6 address of the gateway on the machines'
  network, with no zone and no port, and not an unspecified, multicast or loopback
  address. The provisioner passes it to each machine that it makes. Required.
- `adapter`: the machine adapter. `command` is the path of the adapter's program, and
  `settings` is the path of the adapter's settings file. Required.
- `enrolment_code_file`: the path of the file with the node pool's enrolment code.
  Optional. See [Enrol the access key](#enrol-the-access-key).
- `prebuild_image`: the prebuild image of the node pool's machines, pinned by its
  digest: a name, `@sha256:` and 64 lower-case hexadecimal digits, at most 327
  characters. Each claim sends it, and Qory Apiary rebuilds a target's image when the
  prebuild image changes. Optional; without it, claims get no build.

The pool's Machine limit in Qory Apiary is the only limit on how many machines exist
at once: the provisioner makes a machine for each dispatch that it claims.

Write each path as an absolute path of at most 4096 bytes, with no `.` or `..`
element, no double slash, no trailing slash, and no NUL byte. Keep secrets out of
the settings file: when it contains an access key secret, a run key, a run code or an
enrolment code, `serve` exits with status 1, and the error starts with the fix.

## How the provisioner runs the machine adapter

The provisioner makes no call to a hosting vendor. It runs the machine adapter as
`<command> <name> --settings <file>`, where `<command>` is `adapter.command`,
`<name>` is `check`, `make`, `list`, `log` or `delete`, and `<file>` is
`adapter.settings`. It writes each request to the adapter's standard input and reads
the answer from its standard output, in the documents of `contracts/machines/v1`. When
`serve` starts, it runs `check` before it claims a dispatch, and it exits with status 1
when `check` fails.

The answer of `check` contains offers: the machines that the adapter can make, each
with its vCPUs, memory, disk, architecture and whether it runs virtual machines.
`serve` sends these offers in every claim. Each claimed dispatch has a machine spec,
the least machine that its run needs, and `serve` passes the spec unchanged to `make`.
`serve` releases a claimed dispatch that has no machine spec, with the reason "the
machine was not made: the claim has no machine spec, so the provisioner cannot choose
a machine". The answer of `make` contains the machine's type, such as `m7i.large`.
`serve` keeps the type in the journal and sends it in each `dispatched` of the
dispatch. A machine that `serve` finds by its dispatch id after a restart, or takes
back with no journal entry, has no type, because the answer of `list` contains none,
and its `dispatched` contains no type.

`serve` reads the answers and refusals of Qory Apiary, the documents of
`contracts/provisioner/v1`, by one rule. It ignores a member that the contract does not
define, unless the document's `must_understand` lists it. `must_understand` lists JSON
Pointers ([RFC 6901](https://www.rfc-editor.org/rfc/rfc6901)), counted from the
document's top level. When `must_understand` lists a pointer to a member that `serve`
does not read, `serve` uses nothing in an answer to a claim, and reads a refusal by its
status alone. A `409 lease_expired` that `serve` cannot read changes nothing: `serve`
sends `dispatched` again at the next watch. `serve` matches a member by its exact name:
in a claim answer, `Gateway_URL` is another member than `gateway_url`, `serve` ignores
it, and it never replaces `gateway_url`.

The machine adapter and the provisioner read the documents of `contracts/machines/v1` by
the same rule. The adapter reads each request, and the provisioner reads each answer and
each error document. A document with a member that the contract does not define is read
without it, unless its `must_understand` lists it. When `must_understand` lists a pointer
to a member that the reader does not define, the reader fails with kind `defect`: the
adapter writes an error document and exits with status 1, and the provisioner treats the
adapter's answer as a failure of kind `defect`. Both match a member by its exact name:
a member whose name differs in case is another member. A document that has data after
its one JSON object, or a known member of the wrong type, fails the same way.

The provisioner copies the adapter's standard error, line by line, to the
provisioner's standard error, which also has the provisioner's log. The provisioner
cuts each line at 4096 bytes. It replaces a line with a fixed text when the line
contains what looks like a run code, or a piece of the start data that the provisioner
passes to a machine. The adapter runs with the provisioner's environment,
without any variable whose name starts with `QORY_`. The provisioner kills the adapter
when `make` runs longer than 2 minutes, or another command longer than 1 minute.

## Run one provisioner per node pool

Run one provisioner per node pool. Every 60 seconds, `serve` lists the node pool's
machines. For each machine whose dispatch has no entry in the journal in the
provisioner's state folder, `serve` sends `dispatched` for the dispatch, with no
machine type:

- On 204, the dispatch still runs. `serve` adds the machine to the journal and logs
  `took back the machine for its dispatch`. The journal has no record of the claim's
  lifetime, so `serve` gives the machine the longest lifetime, 10080 minutes.
- On `410 gone`, the dispatch ended. `serve` deletes the machine once it stops, or 3
  minutes after the first `410 gone`.
- On `409 lease_expired` or a signed `403 forbidden`, `serve` deletes the machine.
- After any other failure, such as no answer, a server error, an answer with no valid
  signature or a refusal that `serve` cannot read, `serve` keeps the machine and sends
  `dispatched` again at the next watch. Once the machine has run longer than 10080
  minutes and 15 minutes by its start time in the list, `serve` deletes it.

A stopped or deleting machine, and a machine whose `dispatch_id` does not have the
shape of a dispatch id, get no `dispatched`. `serve` deletes such a machine, except a
deleting machine whose `dispatch_id` does not have that shape, which it leaves as it
is. `serve` logs `found a machine with no journal entry` once for a dispatch id, at the
first of the watches in a row that find the dispatch id with no entry.

Two provisioners of one node pool each take back the other's machines: each sends
`dispatched` for them, deletes them and sends `gone` when their dispatch ends. A
provisioner may also send the first `dispatched` of a machine that the other just
made, with no machine type.

When you rotate the key, which means a new provisioner with a new access key for the
node pool, stop the old provisioner before you start the new one. A new provisioner
with a new state folder starts with an empty journal. It takes back each machine of
the old one whose dispatch still runs, and deletes the others.

## Stop the provisioner

At SIGTERM or SIGINT, `serve` sends no new claim and leaves every machine as it is. When
a claim is open, `serve` waits for its answer and releases a dispatch that it brings, so
Qory Apiary can give the run to another claim at once. This takes up to 70 seconds: 40
for the answer and 30 for the release.

A `make` that runs at the signal finishes first, within 2 minutes. When it fails, `serve`
releases its dispatch and uploads its error, which takes up to 1 minute more. Set the time
limit for the stop, such as `terminationGracePeriodSeconds`, to 3 minutes. A second
SIGTERM or SIGINT ends `serve` at once.

## Enrol the access key

On the first start, while the state folder has no access key, `serve` enrols one with
the node pool's enrolment code (`qecp_…`). Pass the code in one of two ways:

- `enrolment_code_file` in the settings file: the absolute path of the file that Qory
  Apiary writes for a node pool installed with it, such as
  `/run/qory-enrolment/provisioner/code`. The member is optional.
- `QORY_ENROLMENT_CODE` in the environment: the last word, `qecp_…`, of the command that
  you get with **Get the command** on the node pool's **Access key** tab in Qory Apiary.

Set only one of the two. With both set, `serve` exits with status 1, and the error
starts with "Remove QORY_ENROLMENT_CODE from the environment or enrolment_code_file
from the settings file".

While the file is missing, `serve` logs one line that starts with `the enrolment code
file is missing` and reads the file again every 10 seconds. It reads at most 79 bytes
and exits with status 1 on a file longer than 78 bytes, the longest code and a
newline. It removes one trailing newline. When the code is for another kind of node,
`serve` exits with status 1 before it sends a request.

Before `serve` reads the file, it follows the path one link at a time, and checks the
file, each link on the way, and each folder above them:

1. Root or the user that `serve` runs as, uid 65532 in the image, owns each of them.
2. Other users may not write the file or the folders. A folder that root owns with the
   sticky bit set, such as `/tmp`, passes.
3. A group may write them only when it is gid 0, `wheel`, `admin`, or the owner's
   primary group with the owner's name.

Use a regular file, not a folder or a named pipe, and a path through at most 40 links.
If a check fails, `serve` exits with status 1, and the error starts with the fix and
contains the path. An error about an owner or a write permission also contains the
owner's uid.

When the state folder has an access key, `serve` reads neither the file nor the
variable, and logs one line that the one that is set is not used.

## The AWS EC2 adapter

`qory-machines-aws-ec2` makes, lists and deletes EC2 instances, and reads their
console output as the machine log. The image contains it at
`/usr/local/bin/qory-machines-aws-ec2`. To use it, set `adapter.command` to that path,
and `adapter.settings` to the path of its settings file, `aws-ec2.json`.

### Region and credentials

The adapter reads the region from `AWS_REGION`, or else from the instance metadata of
the EC2 instance that it runs on. `AWS_DEFAULT_REGION` has no effect. The adapter uses
only the credentials of the host's instance role, which it reads from the instance
metadata service, and calls EC2 only at the region's standard endpoint. It reads no
AWS config or credentials file.

Each command fails when the environment sets one of these variables to a value that is
not empty: a variable that selects other credentials, a profile, a config or
credentials file, another metadata address, another endpoint, or another certificate
authority, or that turns off the instance metadata. Examples are `AWS_ACCESS_KEY_ID`,
`AWS_PROFILE`, `AWS_EC2_METADATA_DISABLED` and `AWS_ENDPOINT_URL`. The error starts
with `Unset` and the variable's name.

### Settings

`qory-machines-aws-ec2 check` and `make` read the settings file `aws-ec2.json`, one
JSON object:

```json
{
  "subnet_id": "subnet-0123456789abcdef0",
  "security_group_id": "sg-0123456789abcdef0",
  "image_id": "ami-0123456789abcdef0",
  "tags": {"qory:stack": "example-stack"}
}
```

- `subnet_id` and `security_group_id`: the run subnet and the security group of each
  machine's network interface. Required.
- `image_id`: the image that each machine starts from. Required.
- `tags`: at most 20 entries, each a tag key set to its value. Optional. Each machine
  and its volume get these tags after `qory:managed`, `qory:pool` and
  `qory:dispatch_id`. The dry run of `check` sends them too.
- `root_volume_initialization_rate`: the rate in MiB/s at which EBS copies the image's
  snapshot to each machine's root volume. Optional, default 300. 0 or 100 to 300. 0
  turns it off. Set it to 0 when `subnet_id` is in a Local Zone, a Wavelength Zone or an
  Outpost. When EC2 refuses a launch with the rate, `make` sends it once more without
  the rate and logs one line. EC2 allows 5000 MiB/s of initialization at once in a
  region, so at 300 about 16 machines can start together. If machines start and then
  terminate when many start at once, lower the rate or set it to 0.
- `root_volume_throughput`: the gp3 throughput of the root volume in MiB/s. Optional,
  default 500. 125 to 2000, and at most the IOPS / 4.
- `root_volume_iops`: the gp3 IOPS of the root volume. Optional, default 6000, or 500
  per GiB of the root volume when that is less, and at least 3000. 3000 to 80000, and
  at most 500 per GiB of the root volume.

`check` tests the root volume settings against the image's root volume, and `make`
against the volume of the machine. The default throughput and IOPS never fail this
check; a value you set that the volume does not allow fails with the kind `defect`.
With 3000 IOPS, the adapter sends no IOPS, and the volume gets gp3's 3000.

A tag key has 1 to 128 characters, and a tag value 0 to 256 characters, of letters,
digits, spaces and `_ . : / = + - @`. A key may not start with `aws:`, and may not be
`qory:managed`, `qory:pool` or `qory:dispatch_id`, in any case. EC2 accepts at most 50
tags on a resource: the 20 entries and the adapter's 3 tags stay within that limit.
When a member breaks a rule, `check` and `make` fail, and the error starts with the
fix. A file with another member, such as `instance_types`, fails with the error
"Remove every member other than subnet_id, security_group_id, image_id, tags,
root_volume_initialization_rate, root_volume_throughput and root_volume_iops from
aws-ec2.json."

### Instance types

The adapter has no list of instance types. `check` and `make` read the architecture
of `image_id` with `ec2:DescribeImages`, the zone of `subnet_id` with
`ec2:DescribeSubnets`, the instance types of the region with
`ec2:DescribeInstanceTypes`, and the types that the zone offers with
`ec2:DescribeInstanceTypeOfferings`. They use only the types that the zone offers,
that are sold on demand, and that run the image's architecture. With an x86_64 image,
a machine spec for arm64 gets no offer and no machine; with an arm64 image, arm64
types work the same way.

The answer of `check` contains the offers that no other offer covers. One offer covers
another when it has at least its vCPUs and memory, the same architecture, and
virtualization when the other has it. Qory Apiary uses offers only to test whether
any offer fits a run's machine type, so a covered offer adds no machine type. Each
offer has a disk of 16384 GiB, the largest root volume that the adapter makes, because
`make` sizes the root volume to the machine spec. vCPUs above 1024 and memory above
8388608 MiB are cut to those values, the most that an offer may have. `check` fails with
the kind `defect` when the zone offers no type for the image's architecture. It sends at
most two `ec2:RunInstances` dry runs: one for the first type that `make` would start,
and one with `CpuOptions` for the first type that needs them for nested virtualization.

`make` starts the first type that fits the machine spec: the type with the fewest
vCPUs, then the least memory, then the lowest on-demand Linux price in the region,
then the first by name. A type with no price comes after the types of its size that
have one. A type fits when it has at least the spec's vCPUs and memory, runs the
spec's architecture, and, when the spec sets `virtualization`, is a bare metal type or
has nested virtualization. When the spec's `disk_gib` is larger than 16384, the
largest root volume that the adapter makes, `make` fails with the kind `defect` before
any EC2 call. For virtualization on a type that is not bare metal, `make` turns on
nested virtualization with `CpuOptions`. The root volume is gp3 and encrypted, is
deleted with the machine, and its size is the larger of the spec's `disk_gib` and the
size of the root volume of `image_id`. When EC2 has no capacity for a type in the
subnet's zone (`InsufficientInstanceCapacity`), `make` tries the next type that fits, at
most 8 types, and then returns the last error. When no type fits, `make` fails with the
kind `defect`. A dispatch id gets one machine: each start sends a client token made of
the dispatch id and the type, and before the first start, `make` looks for a machine
with the dispatch id in its `qory:dispatch_id` tag. EC2 lists a new machine after a
short delay, so a second `make` with the same dispatch id right after the first can
start a second machine of another type.

### Prices

The adapter reads the prices with `pricing:GetProducts` of the AWS Price List Query
API, at `https://api.pricing.us-east-1.amazonaws.com`, whatever the region of the
machines: the API runs only in a few regions, and us-east-1 returns the prices of
every region. It reads the hourly on-demand price in USD for the region, Linux,
shared tenancy, no software, and capacity status `Used`, for the product families
`Compute Instance` and `Compute Instance (bare metal)`. One lookup has a time limit of
20 seconds. When the lookup fails, `check` and `make` go on: they log one line that
starts with "Give the instance role pricing:GetProducts", and use the prices of the
cache, or no prices. The cache file records the time of the failed lookup, and
`check` and `make` try no lookup until 1 hour after it.

### Cache

The adapter keeps the instance types, the types of each zone, and the prices in one
JSON file per region, `qory-machines-aws-ec2/<region>.json`, in the folder that Go's
`os.UserCacheDir` returns: `$XDG_CACHE_HOME`, or else `$HOME/.cache`. In the image,
which runs as the user `nonroot`, that is
`/home/nonroot/.cache/qory-machines-aws-ec2/<region>.json`. The folder has mode 0700
and the file 0600.

- Each of the three parts is read again from AWS when it is 24 hours old. The types of
  the region are also read again when the zone offers a type that the file lacks.
- When a read fails, the adapter uses the part in the file and logs one line. A failed
  read of the types or of the zone's types with no part in the file fails the command.
- When `HOME` and `XDG_CACHE_HOME` are both unset, or the folder cannot be written,
  `check` and `make` still work: they log one line, and read the types and prices from
  AWS on every call. Give the adapter a writable home folder, or set
  `XDG_CACHE_HOME` to a writable folder, to keep the file between calls.

### Instance role policy

The AWS EC2 adapter calls EC2 with the credentials of the instance role of the host
that runs the provisioner and the adapter. This IAM policy contains the actions that
the adapter calls. It limits launches to instances tagged `qory:managed=true`, and
limits deletes and console reads to the machines of one node pool. Replace these
example values before you attach it to the instance role:

- `<region>` and `<account-id>`: the region and the account of the machines.
- `subnet-0123456789abcdef0`, `sg-0123456789abcdef0` and `ami-0123456789abcdef0`:
  `subnet_id`, `security_group_id` and `image_id` in `aws-ec2.json`.
- `np_0123456789abcdef`: the node pool's id, the value of each machine's `qory:pool`
  tag.

```json
{
  "Version": "2012-10-17",
  "Statement": [
    {
      "Sid": "LaunchInstance",
      "Effect": "Allow",
      "Action": "ec2:RunInstances",
      "Resource": "arn:aws:ec2:<region>:<account-id>:instance/*",
      "Condition": {
        "StringEquals": {
          "aws:RequestTag/qory:managed": "true",
          "ec2:MetadataHttpTokens": "required"
        },
        "ForAllValues:StringEquals": {
          "aws:TagKeys": ["qory:managed", "qory:pool", "qory:dispatch_id"]
        },
        "NumericLessThanEquals": {
          "ec2:MetadataHttpPutResponseHopLimit": "1"
        }
      }
    },
    {
      "Sid": "LaunchVolume",
      "Effect": "Allow",
      "Action": "ec2:RunInstances",
      "Resource": "arn:aws:ec2:<region>:<account-id>:volume/*",
      "Condition": {
        "StringEquals": {
          "aws:RequestTag/qory:managed": "true"
        },
        "ForAllValues:StringEquals": {
          "aws:TagKeys": ["qory:managed", "qory:pool", "qory:dispatch_id"]
        },
        "Bool": {
          "ec2:Encrypted": "true"
        }
      }
    },
    {
      "Sid": "LaunchNetworkInterface",
      "Effect": "Allow",
      "Action": "ec2:RunInstances",
      "Resource": "arn:aws:ec2:<region>:<account-id>:network-interface/*",
      "Condition": {
        "Bool": {
          "ec2:AssociatePublicIpAddress": "false"
        }
      }
    },
    {
      "Sid": "LaunchFromSettings",
      "Effect": "Allow",
      "Action": "ec2:RunInstances",
      "Resource": [
        "arn:aws:ec2:<region>:<account-id>:subnet/subnet-0123456789abcdef0",
        "arn:aws:ec2:<region>:<account-id>:security-group/sg-0123456789abcdef0",
        "arn:aws:ec2:<region>::image/ami-0123456789abcdef0"
      ]
    },
    {
      "Sid": "TagAtLaunch",
      "Effect": "Allow",
      "Action": "ec2:CreateTags",
      "Resource": [
        "arn:aws:ec2:<region>:<account-id>:instance/*",
        "arn:aws:ec2:<region>:<account-id>:volume/*"
      ],
      "Condition": {
        "StringEquals": {
          "ec2:CreateAction": "RunInstances"
        }
      }
    },
    {
      "Sid": "Describe",
      "Effect": "Allow",
      "Action": [
        "ec2:DescribeInstances",
        "ec2:DescribeImages",
        "ec2:DescribeInstanceTypes",
        "ec2:DescribeInstanceTypeOfferings",
        "ec2:DescribeSubnets"
      ],
      "Resource": "*"
    },
    {
      "Sid": "ReadPrices",
      "Effect": "Allow",
      "Action": "pricing:GetProducts",
      "Resource": "*"
    },
    {
      "Sid": "TerminateAndReadConsole",
      "Effect": "Allow",
      "Action": ["ec2:TerminateInstances", "ec2:GetConsoleOutput"],
      "Resource": "arn:aws:ec2:<region>:<account-id>:instance/*",
      "Condition": {
        "StringEquals": {
          "ec2:ResourceTag/qory:managed": "true",
          "ec2:ResourceTag/qory:pool": "np_0123456789abcdef"
        }
      }
    }
  ]
}
```

What each statement allows, and why:

- `LaunchInstance` allows `ec2:RunInstances` to make an instance only with the tag
  `qory:managed` set to `true`, no tag keys other than `qory:managed`, `qory:pool` and
  `qory:dispatch_id`, IMDSv2 required, and a metadata hop limit of 1. The adapter
  sends each make with these tags and metadata options. If `aws-ec2.json` has `tags`,
  add each key of `tags` to `aws:TagKeys`. Without those keys, `check` fails with
  `UnauthorizedOperation`.
- `LaunchVolume` allows the volumes of a launch only with the same tags, and only
  encrypted. The adapter marks the root volume encrypted. Add the keys of `tags` to
  its `aws:TagKeys` too.
- `LaunchNetworkInterface` allows the network interface of a launch only without a
  public IP address. The adapter sends `AssociatePublicIpAddress` set to false.
- `LaunchFromSettings` allows a launch only into the subnet and the security group of
  `aws-ec2.json`, and only from its image.
- `TagAtLaunch` allows `ec2:CreateTags` only inside `ec2:RunInstances`, which tags the
  instance and its volume as it makes them. The adapter tags nothing after a launch.
- `Describe` allows `ec2:DescribeInstances`, which lists the node pool's machines and
  finds a machine by its dispatch id; `ec2:DescribeImages`, which reads the image's root
  device, the size of its root volume and its architecture;
  `ec2:DescribeInstanceTypes`, which reads the vCPUs, memory, architectures,
  virtualization and usage classes of every type in the region;
  `ec2:DescribeSubnets`, which reads the zone of `subnet_id`; and
  `ec2:DescribeInstanceTypeOfferings`, which reads the types that zone offers. None of
  these actions accepts a limit to a resource, so the resource is `*`.
- `ReadPrices` allows `pricing:GetProducts`, which reads the on-demand prices of the
  instance types. The action accepts no limit to a resource, so the resource is `*`.
- `TerminateAndReadConsole` allows `ec2:TerminateInstances` and
  `ec2:GetConsoleOutput` only on instances with the tags `qory:managed` set to `true`
  and `qory:pool` set to the node pool's id. The adapter deletes machines and reads
  their logs with these actions.

`qory-machines-aws-ec2 check` sends `ec2:RunInstances`, at most twice, and
`ec2:DescribeInstances` as dry runs, and a dry run needs the same permissions as the
call. The policy has no condition on `ec2:InstanceType`: if you add one, allow every
type that a machine spec of your machine types may fit, or `check` or `make` fails
with `UnauthorizedOperation`. The dry run of
`ec2:RunInstances` sends the placeholder pool id `np_0000000000000000` as the
`qory:pool` tag. Keep the `RunInstances` statements free of a condition on the value
of `qory:pool`: if they require the node pool's id, `check` fails with
`UnauthorizedOperation`.

The policy contains no `iam:PassRole`, so no machine gets an instance role.

When the instance role lacks an EC2 permission, the adapter's error starts with "Give
the instance role the EC2 rights that the EC2 machine adapter needs" and contains the
action that failed.

The adapter calls these endpoints over HTTPS: `ec2.<region>.amazonaws.com` and
`api.pricing.us-east-1.amazonaws.com`. It also reads the instance metadata service at
`169.254.169.254`, or `[fd00:ec2::254]` with IPv6.

If the account's default EBS encryption key is a customer managed KMS key, also allow
`kms:CreateGrant`, `kms:GenerateDataKeyWithoutPlaintext` and `kms:Decrypt` on that
key. Without them, the launch of the encrypted root volume fails, and the machine
does not start.

```json
{
  "Sid": "UseEbsKey",
  "Effect": "Allow",
  "Action": ["kms:CreateGrant", "kms:GenerateDataKeyWithoutPlaintext", "kms:Decrypt"],
  "Resource": "arn:aws:kms:<region>:<account-id>:key/<key-id>"
}
```

## The Kubernetes adapter

`qory-machines-kubernetes` makes one pod for each run, and one Secret with the files that
the run starts with. The image contains it at `/usr/local/bin/qory-machines-kubernetes`. To
use it, set `adapter.command` to that path, and `adapter.settings` to the path of its
settings file, `kubernetes.json`.

The cluster must support
[user namespaces for pods](https://kubernetes.io/docs/concepts/workloads/pods/user-namespaces/)
(`hostUsers: false`): Kubernetes 1.36, or an earlier version with the feature gate
`UserNamespacesSupport` on, Linux 6.3 on the nodes, and containerd 2.0 or CRI-O 1.25.

### Settings

```json
{
  "namespace": "example-runs",
  "image": "registry.example.com/qory/machine@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef",
  "image_pull_secret": "example-pull",
  "runtime_class": "example-sandbox",
  "architecture": "amd64",
  "largest_machine": {"vcpus": 8, "memory_mib": 16384, "disk_gib": 80},
  "run_files": "/etc/qory-run",
  "kubeconfig": "/etc/qory-provisioner/kubeconfig"
}
```

- `namespace`: the namespace of the run pods. Use it for nothing else. Required. Set the
  label `pod-security.kubernetes.io/enforce: baseline` on it: without the label, someone
  with a stolen Hive token can take over a node.
- `image`: the machine image, `images/machine` of
  [qory](https://github.com/qoryai/qory), pinned by its digest. Required.
- `image_pull_secret`: the name of the Secret in `namespace` that pulls `image`. Optional.
- `runtime_class`: the name of a RuntimeClass of the cluster, not of its handler. The class
  must run [Sysbox](https://github.com/nestybox/sysbox), the only sandbox supported now.
  There is no default. Required.
- `architecture`: `amd64` or `arm64`, the architecture of the nodes and of `image`.
  Required.
- `largest_machine`: the largest machine that a run can get, with `vcpus` from 1 to 1024,
  `memory_mib` from 512 to 8388608 and `disk_gib` from 1 to 65536. Required. Set it to what
  one node has free.
- `run_files`: the absolute path of the folder with the files that each run gets. Required.
  Put a `forager.yaml` in it, or no run starts. Copy the example in
  [The machine image](https://github.com/qoryai/qory/blob/main/docs/run.md#the-machine-image),
  and write `runc` for `<runtime>` and your pool's registry for `registry.example`. The same
  section lists the optional files. A file cannot be called `start-data`. The files have at
  most 1008 KiB together.
- `kubeconfig`: the absolute path of a kubeconfig. Leave it out when Hive runs in the
  cluster of the run pods.

### Access

Without `kubeconfig`, the adapter uses the service account of Hive's pod, with the token
and the certificate authority that Kubernetes mounts there. In both cases, keep Hive's
service account in a namespace other than `namespace`. Otherwise someone with its token can
get a token that does not expire.

With `kubeconfig`, it uses the current context of that file. The cluster can have `server`,
an `https` address, `certificate-authority-data` and `tls-server-name`. The user must have a
`token`, and nothing else. Any other member of the two is refused, such as `exec`,
`tokenFile`, a client certificate, `proxy-url` or `insecure-skip-tls-verify`.

Hive needs these rights in `namespace`, and no others:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: hive
  namespace: example-runs
rules:
  - apiGroups: [""]
    resources: [pods]
    verbs: [create, get, list, delete]
  - apiGroups: [""]
    resources: [pods/log]
    verbs: [get]
  - apiGroups: [""]
    resources: [secrets]
    verbs: [create]
```

Protect Hive's token as a secret. With it, someone can start pods in `namespace`, also
without the sandbox, end runs and read their logs. Such a pod can mount a Secret of
`namespace` by its name: the pull secret, or the one of a run that is starting, whose run
code then works for that person.

`check` tests the access, the rights, the settings and `run_files`, and makes nothing. It
does not test that the image can be pulled, or that a node has room for `largest_machine`.

### What the network must block

A run pod may reach the gateway and nothing else, and only its node may connect to it. Use a
NetworkPolicy that selects every pod of `namespace` and allows only connections to the
gateway's address and port, and a network plugin that applies it also to root in the pod.
Together they must block:

- the Kubernetes API,
- the cloud's metadata address, `169.254.169.254`,
- all ports of all nodes, such as the kubelet's 10250, and ping,
- IPv6, also between the pod and its node: by the policy, or off on the node. Off in the pod
  alone is not enough,
- the internet and other pods, also DNS and other UDP,
- connections to a run pod, except from its node, which Kubernetes always allows,
- packets with a sender address that is not the pod's.

Before its run starts, each pod tests the Kubernetes API, the metadata address, the node's
port 10250, a ping to the node, and an IPv6 ping to all neighbours. The test takes 3 to 8
seconds. When one of them answers, or the gateway does not, the pod tries again for 2
minutes and then ends, and the machine log has the cause. So a cluster whose plugin leaves
one of them open starts no run. The test covers nothing else in the list.

### Size of a run

A pod gets exactly the vCPUs, memory and disk of the run's machine type, reserved on its
node. `disk_gib` covers all that the pod writes: the images and containers of its Docker,
the work and the log. The images of the machine use about 3 GB of it. Choose the disk of a
machine type with room to spare: when Kubernetes finds that a pod wrote more, it ends the pod
within about 2 seconds. Work that the run has not pushed is then lost, and the machine log
has only the cause.

Set the pool's Machine limit in Qory Apiary to the number of runs that fit in the cluster.
When no node takes a pod in 90 seconds, `make` deletes the pod, and the run shows as failed
and waits again. While `make` waits for a node, Hive claims no other run.

### Log and end of a run

The machine log is the log of the run's container. When Kubernetes ends a pod or cannot
start it, the last line is the cause. An image that cannot be pulled shows there too, up to
18 minutes later.

Hive lists the pods every 60 seconds. When a pod is finished, Hive uploads its log and
deletes the pod, which frees the place for the next run. Kubernetes then removes the pod's
Secret.
When a node is lost, its pods stay until the node returns or you remove it from the cluster,
and they count against the Machine limit.

## Build

Use Go 1.27.5, the version in `go.mod` and `mise.toml`.

```
go build -o qory-provisioner ./cmd/qory-provisioner
go build -o qory-machines-aws-ec2 ./cmd/qory-machines-aws-ec2
go build -o qory-machines-kubernetes ./cmd/qory-machines-kubernetes
```

## Run the checks

Run these from the repository's root. CI runs the same checks, with `go test` and
without `-race`.

```
test -z "$(gofmt -l .)"
go vet ./...
go build ./...
go test -race ./...
go run github.com/mgechev/revive@v1.16.0 -config revive.toml -set_exit_status ./...
```

## Image

`Dockerfile` builds the image:

```
docker build --build-arg VERSION=dev -t qory-provisioner .
```

The image runs `qory-provisioner serve` as uid 65532 and gid 65532, with the volume
`/var/lib/qory-provisioner`, 0700. The image also contains the AWS EC2 adapter at
`/usr/local/bin/qory-machines-aws-ec2` and the Kubernetes adapter at
`/usr/local/bin/qory-machines-kubernetes`, and sets `AWS_EC2_METADATA_V1_DISABLED=true`,
so that the AWS SDK reads the instance metadata only with an IMDSv2 token.

A release publishes the image to `ghcr.io/qoryai/hive`: for the git tag `vX.Y.Z`,
`.github/workflows/release.yml` builds it for linux/amd64 and linux/arm64, tags it
`X.Y.Z`, `X.Y` and `latest`, and publishes the GitHub release with the version's section
of `CHANGELOG.md`. A git tag without that section publishes nothing.

`.github/workflows/prerelease.yml` builds a pre-release image for the same platforms
when you push to the branch `prerelease`, or when you run the workflow from the
**Actions** tab once the workflow file is on the default branch. It publishes the
image to the same package by digest, tags it `sha-` and the commit's first 7
characters, and writes the digest in the run's summary.

## The machine image

Each machine that the provisioner makes boots from a machine image. The image needs three
systemd units and the engine hook for its container engine. Their files are in
`machine/` in this repository, and in `/usr/share/qory-provisioner/machine/` in the
provisioner image.

1. Install the start unit, which runs qory and powers the machine off:
   - `qory-machine.service` as `/etc/systemd/system/qory-machine.service`, mode 0644;
   - `qory-machine-start` as `/usr/local/libexec/qory/qory-machine-start`, mode 0755.
2. Install the engine hook, which sets up and starts the container engine, and its
   drop-in, which starts the engine after the start unit has written the engine's
   configuration. For Docker:
   - `qory-machine-engine-docker` as `/usr/local/libexec/qory/qory-machine-engine`,
     mode 0755;
   - `qory-machine-engine-docker.conf` as
     `/etc/systemd/system/qory-machine.service.d/engine.conf`, mode 0644.

   Install both from the same hive revision as the start unit. Without the hook, every
   machine powers off. Without `engine.conf`, Docker can start before the start unit
   writes its configuration, and then runs without the engine proxy, with no error.
3. Install the swap unit, which turns on a 4 GiB swap file, `/swapfile`, at boot unless
   swap is on. When it fails, the machine starts without swap:
   - `qory-machine-swap.service` as `/etc/systemd/system/qory-machine-swap.service`,
     mode 0644;
   - `qory-machine-swap` as `/usr/local/libexec/qory/qory-machine-swap`, mode 0755.
4. Install the start-data unit for the image's vendor. On EC2, it reads the start data
   from the user data:
   - `qory-machine-data-aws-ec2.service` as
     `/etc/systemd/system/qory-machine-data-aws-ec2.service`, mode 0644;
   - `qory-machine-data-aws-ec2` as `/usr/local/libexec/qory/qory-machine-data-aws-ec2`,
     mode 0755.
5. Enable the three units:

   ```
   systemctl enable qory-machine.service qory-machine-swap.service qory-machine-data-aws-ec2.service
   ```
6. Write `/home/qory/.config/qory/forager.yaml`, which `qory run` reads as the user
   `qory`: copy the example in
   [qory's docs](https://github.com/qoryai/qory/blob/main/docs/run.md#the-machine-image),
   and write `sysbox-runc` for `<runtime>`, your images for each `ref`, your pool's
   registry for `registry.example`, and the uid and gid of `qory` for `user`.
   The image needs [Sysbox](https://github.com/nestybox/sysbox), registered in Docker as
   `sysbox-runc`.

The start unit runs the engine hook as root, with one word each time:

1. `name`: the hook prints the name of the start step, 1 to 30 letters, digits and
   spaces. The Docker hook prints `start Docker`.
2. `unit`: the hook prints the engine's systemd unit: a letter or digit, then letters,
   digits and `_.@:-`, ending in `.service`, at most 255 characters. The Docker hook
   prints `docker.service`.
3. `prepare`: the hook reads the engine proxy password, one line on stdin, and writes
   the engine's configuration. The Docker hook writes `/etc/docker/daemon.json` and
   `/etc/docker/certs.d`. On failure, the hook prints one line that starts with its fix.
4. `start`: after the start unit sends READY to systemd, the hook starts the engine and
   returns when the engine is up.
5. `log`: only after a failed `start`, the hook prints the last 20 lines of the engine's
   log. The start unit prints them to the console with the password replaced by
   `[hidden]`, and without the lines that contain `qak_`, `qrk_` or `qecr_`.

The hook prints nothing that contains the password. The start unit runs the hook only
when the hook is a regular file, and the hook and each folder above it (`/`, `/usr`,
`/usr/local`, `/usr/local/libexec` and `/usr/local/libexec/qory`) are owned by root, are
not links, and no group or other user can write them. Otherwise the machine powers off.
For a `/usr/local` that a group can write, the console shows "Make /usr/local not a
link, owned by root and writable by no group or other user. The engine hook runs only
then." For a missing hook, it shows "Install the engine hook at
/usr/local/libexec/qory/qory-machine-engine as a regular file. The path is missing, a
symbolic link or not a regular file."

The start unit reads the start data from `/run/qory-machine-start/start-data`, and the
blocked addresses from `/run/qory-machine-start/blocked-addresses`. A start-data unit, a
unit of the instance admin, cloud-init, or a step on a bare host can write the files.
Each writer follows this rule:

- Make the folder `/run/qory-machine-start` as root, mode 0700.
- Write each file to a temporary file in that folder, mode 0600, then rename the
  temporary file to `start-data` or `blocked-addresses`. On failure, leave neither file.
- Finish before `qory-machine.service` starts. A systemd unit sets
  `Before=qory-machine.service`.

`blocked-addresses` has one IPv4 or IPv6 address per line, at most 16 lines, and no
blank line. It lists the addresses of the vendor's instance metadata
service. The start-data unit for EC2 writes these two lines:

```
169.254.169.254
fd00:ec2::254
```

Before the engine starts, the start unit drops every packet to each address, with
`iptables` for an IPv4 address and `ip6tables` for an IPv6 address, in the `raw`
table's `PREROUTING` and `OUTPUT` chains. Install the start unit and the start-data
unit from the same hive revision: a start unit of this revision powers off a machine
whose start-data unit writes no `blocked-addresses`.

The start unit fails when the folder path is a link, is not a folder, or is a folder
that another user owns. For each file, it fails on a symbolic link, on a file that is
not a regular file, and on a file that root does not own. When `start-data` is missing
or empty, it prints "Install the start-data unit for this machine's vendor.
/run/qory-machine-start/start-data does not exist or is empty." When
`blocked-addresses` is missing or empty, it prints "Install the start-data unit and
qory-machine-start from one hive revision.
/run/qory-machine-start/blocked-addresses does not exist or is empty." It also fails on
a `blocked-addresses` file with a line that is not an address, or with more than 16
lines. Each failure powers the machine off. The start unit deletes each file after the
read. A failed start-data unit for EC2 powers the machine off.

Just before `qory run`, the start unit writes the steps of the machine's start to
`/var/lib/qory-machine/steps.jsonl`, owner root, mode 0644, and passes the file to
`qory run` with `--machine-steps-file`. Each line is one JSON object, in the order the
steps ran, with times in UTC to the millisecond:

```
{"name":"start Docker","started":"2026-11-06T00:31:44.120Z","ended":"2026-11-06T00:31:58.904Z"}
```

The steps are `boot`, `read start data`, `set firewall`, the engine hook's step and
`write run code`. The engine hook gives its step's name: `start Docker` for the Docker
hook. `boot` runs from the kernel's start to the start of the script. Each
other step runs from the end of the step before it, or from the start of the script
when there is no boot line, to its stage line. The times come from `/proc/uptime`, so a
change of the clock during the start does not reorder the steps. When `/proc/uptime`
cannot be read or has no number, the times come from the clock, and the file has no
`boot` line. The file contains no value of the start data.

The start unit first removes any `steps.jsonl`, so a file from the machine image never
stays. It writes the file only when `/var/lib/qory-machine` is a folder, not a link,
that root owns and that no group or other user can write. When the write fails or is
skipped, the start unit prints one line to the console that starts with the fix, leaves
no `steps.jsonl`, and runs `qory run` without `--machine-steps-file`. When
`/var/lib/qory-machine` is a link, the start unit removes and writes no `steps.jsonl`
in the folder that it links to.

After the steps file, the start unit starts a background job, and `qory run` does not
wait for it. The job waits up to 3 minutes for the boot to finish, with
`systemctl is-system-running --wait`, then prints the output of
`systemd-analyze critical-chain` with the engine hook's unit to the console, with a
time limit of 5 seconds. When `timeout` or `systemd-analyze` is not on `PATH`, the boot
does not finish in time, or a command fails, the job prints nothing.

After `qory run` exits, the start unit waits 90 seconds before it powers the machine
off. The provisioner reads the console every 60 seconds while the machine runs. Once
the dispatch has ended, the provisioner waits until the machine is stopping or
stopped, at most 3 minutes, and then uploads the last console output with text that
it read since the provisioner started, and deletes the machine. After a stop, EC2 can
return only the console output from the boot, so the provisioner uploads the output
that it reads after the stop only when it has no earlier read with text.

The machine image may contain the file `/etc/qory/run-code-lines`. It sets where
the machine gets its images and the runtime from: the registry, reached through the
gateway. After the run code, the start unit writes a newline and the file's content
into the run code file, and `qory run` reads the lines. The file has at most three
lines, each of a different kind and none blank:

- `registry <host>`: the registry's host, with an optional `:<port>` from 1 to 65535.
  The host has a dot or a colon, or is `localhost`.
- `apiary <url>`: the address of the Qory Apiary instance, `https://<host>[:<port>]`,
  or `http://` when the host is `localhost` or a `127.x.x.x` address. The scheme is in
  lowercase. The address has no user, path, query or fragment.
- `runtimes <folder>`: an absolute path with no `//`, `.`, `..` or trailing `/`, except
  the root `/`.

Write the file when you build the machine image. Without the file, the run code file
contains the run code alone. The start unit fails on every file that `qory run`
would refuse, and on a few more: a symbolic link, a file that is not regular or that
another user owns, a file that root cannot read, an empty file, a blank line, a
repeated line, any other line, a control character or a byte above 126, a `qecr_`,
`qak_` or `qrk_` in any letter case, or a run code file of more than 1024 bytes. It
prints one line to the console that starts with the fix and shows the file's path and
the broken rule, and no line of the file. Then it powers the machine off before
`qory run` starts.

## Licence

Apache License 2.0; see [LICENSE](LICENSE) and [NOTICE](NOTICE). *Qory* is a trademark of
8wonders GmbH; see [TRADEMARKS.md](TRADEMARKS.md).
