# Security policy

TUPAC runs untrusted code on machines people care about, so security reports are welcome and
taken seriously.

## Reporting a vulnerability

**Please do not report security problems in public issues, discussions or pull requests.**

Report them privately through GitHub:
[**Report a vulnerability**](https://github.com/swissmarley/tupac/security/advisories/new)
(the *Security* tab of the repository, then *Report a vulnerability*).

Include what you can of:

- the affected component (`tupacd`, `tupac-vmm`, `tupac-agent`, the CLI, the dashboard,
  TupacBar, the cluster protocol) and the version or commit (`tupac version`);
- the host setup: Mac model, macOS version, relevant parts of `tupac.toml`;
- the steps to reproduce, and what an attacker gains;
- whether the attacker needs to be inside a sandbox, on the tailnet, on the LAN, or a local
  user of the Mac.

You will receive an acknowledgement within a few days. Once the problem is confirmed, a fix is
prepared privately and released together with an advisory that credits you, unless you prefer
to stay anonymous. Please give us a reasonable time to ship the fix before disclosing details.

## Scope

Especially relevant are:

- escapes from a sandbox to the host, or between sandboxes;
- bypasses of network policy: reaching the LAN, the Mac, the tailnet or metadata addresses from
  an `internet-only` or `isolated` sandbox, or getting around egress rules;
- authentication or authorization bypasses in the API, previews, the dashboard or the cluster
  protocol, including a key acting outside its scopes or selector;
- ways to obtain API keys, session cookies or certificates, or to abuse the internal CA;
- denial of service of the host from inside a sandbox beyond its configured resources.

Vulnerabilities in Apple's Virtualization.framework, the hypervisor or macOS itself should be
reported to Apple (<https://security.apple.com>). Tell us as well if TUPAC can mitigate them.

## Supported versions

Security fixes go into `main` and ship in the next [release](https://github.com/swissmarley/tupac/releases).
Only the latest release (and `main`) is supported: upgrade to get fixes (see
[upgrading](docs/operations.md#upgrading)).

## Hardening

See the [security model](docs/security.md) for how TUPAC isolates sandboxes and a hardening
checklist for hosts.
