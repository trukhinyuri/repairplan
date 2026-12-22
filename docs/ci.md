# How it's built and tested

Everything runs on my own two computers, an ARM64 Linux machine and a Mac. Only Dependabot looks for updates on a machine of GitHub.

| Machine | What runs there |
|---|---|
| Ubuntu | formatting, `go vet`, staticcheck, govulncheck, shellcheck, actionlint, zizmor, and the tests with the race detector |
| Ubuntu | a real Prometheus, a real API server with 1,000 simulated nodes, Terraform and OpenTofu in the oldest and the newest supported version, a dry run of the release |
| Fedora | the tests, and the image, built from the same commit, in [kind](https://kind.sigs.k8s.io) clusters with two versions of Kubernetes |
| Omarchy and Windows 11 | the tests |
| macOS, on the Mac | the tests |
| Ubuntu with Rosetta, on the Mac | the tests as x86-64 programs |

## Self-hosted runners and a public repository

GitHub [advises against this](https://docs.github.com/en/actions/reference/security/secure-use#hardening-for-self-hosted-runners), because anybody can open a pull request and its code would run on your computer. These are the rules that make it acceptable here:

- **The decision isn't made in the repository.** A pull request can change the workflow file, so a condition in that file protects nothing. A small service on each computer asks GitHub who started a run, from which file, and whose code it is. Only a run that I started, with code from this repository, gets a machine.
- **A run from a fork is refused**, even if I approve it by mistake. If one still slips in between the last check and the start, its machine is destroyed as soon as the service sees it.
- **One job, one machine.** Each job starts in a clean virtual machine that is registered with GitHub for this job only. Afterwards its disk is thrown away. On the Mac, the machine goes back to a clean snapshot.
- **The job has no root and no way into my network.** The machine's firewall lets it reach the internet and itself. No job starts unless that rule is in place. On Linux the start also tries the way to my network, once as the job's user and once under a number that a container of the job would have, and the firewall has to refuse both.
- **The machine gets no GitHub sign-in**, only the short-lived token of its job. That token can only read, except in the release and in the deployment of the page.

The price is that a pull request from a fork has no checks at first. I read it, push it to a branch here and open a pull request from that branch, and the checks run there.

## No Docker

The machines have no Docker and the jobs have no root. So `ko` builds the image without a daemon, Prometheus and the API server run as plain programs, and rootless Podman runs the nodes of the kind clusters.

## Supply chain

- Actions are pinned to a commit, and GitHub refuses any that aren't. kubectl, Prometheus, shellcheck and zizmor are pinned to a checksum in [hack/tools.sh](../hack/tools.sh), the other programs to a version.
- A release needs a signed tag on a commit that has passed on every machine. The tag can't be moved, and the release can't be changed once it's published.
- The binaries and the image have a signed build provenance:

```bash
gh attestation verify repairplan_linux_amd64.tar.gz --repo trukhinyuri/repairplan
```

The provenance shows which commit and workflow made a file. It also says that the machine was self-hosted, so you're trusting my computer and not GitHub's.
