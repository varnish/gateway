# Security Policy

## Reporting a vulnerability

Please do not report security vulnerabilities through public GitHub issues,
discussions or pull requests.

Report them privately through GitHub's private vulnerability reporting:
<https://github.com/varnish/gateway/security/advisories/new>

Include as much of the following as you can:

- The component affected (operator, chaperone, ghost VMOD, Helm chart or container image)
- The version or image tag you tested
- Steps to reproduce, or a proof of concept
- The impact as you understand it

We will acknowledge your report, keep you informed while we work on a fix, and
credit you in the advisory unless you ask us not to.

## Supported versions

Varnish Gateway is pre-1.0. Security fixes are made on `main` and shipped in
the next release; we do not backport fixes to older minor versions. Please make
sure you can reproduce the issue on the latest release before reporting.

## Scope

In scope:

- The operator, chaperone and ghost VMOD in this repository
- The Helm chart published at `oci://ghcr.io/varnish/charts/varnish-gateway`
- The `ghcr.io/varnish/gateway-operator` and `ghcr.io/varnish/gateway-chaperone` images

Vulnerabilities in Varnish Cache or Varnish Enterprise itself should be
reported to those projects. If you are unsure where an issue belongs, report it
here and we will route it.
