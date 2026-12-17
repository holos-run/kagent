# Group namespace authorization

By default the controller uses `NoopAuthorizer`: every authenticated caller may
take every action in every watched namespace. The shipped controller can
instead grant namespaces to groups from a policy file. The
[authorizer](../../go/core/internal/namespaceauth/authorizer.go) implements
`auth.CollectionAuthorizer`, so it applies to every service that takes the
authorizer, over gRPC, HTTP, MCP, and A2A alike.

## Policy file

The file is YAML or JSON:

```yaml
# Principal claim that lists the caller's groups. Defaults to "groups".
groupsClaim: groups
# Groups that may take every action everywhere.
adminGroups:
  - /platform/owners
# Groups that may take every action in each namespace.
namespaces:
  team-a:
    - /projects/team-a/roles/owner
    - /projects/team-a/roles/editor
```

Unknown fields, empty group names, and invalid namespace names are errors.
Group names match exactly, so write them as the token carries them: an OIDC
provider that sends full group paths needs full paths here. A policy that
grants nothing denies every caller, and the controller warns at startup.

Groups come from the authenticated principal's claims: the bearer JWT's claims
in `trusted-proxy` mode, and the TokenReview groups for Kubernetes service
accounts. The groups claim may be a string or a list of strings. Do not grant
broad Kubernetes groups such as `system:authenticated` or
`system:serviceaccounts`, which every service account in the cluster holds.
`insecure` mode carries no groups, so a policy there denies every user caller;
the controller warns at startup.

A caller's groups are those of its current token. A change to a person's groups
takes effect when the proxy forwards a new token, after a refresh or a new
sign-in.

## Decisions

| Caller | Namespaced resources | Own Sessions, Checkpoints, Sandboxes, Memory, ScheduledRuns | Other resources with no namespace |
| --- | --- | --- | --- |
| In an admin group | All | Allowed | Allowed |
| In a group granted the namespace | Allowed | Allowed | Denied |
| In a group granted another namespace | Denied | Allowed | Denied |
| In no granted group | Denied | Denied | Denied |

Every verb is treated alike, and `Scope` ignores the verb. A namespace missing
from the policy, such as the controller's own, is open only to admin groups.

Sessions and the other records in the middle column have no namespace of
their own; the store keeps each creator's records apart. Creating a Session
requires the target Agent's namespace, and a stored Session is checked again
with its Agent's namespace when it is read, continued, or listed, so a caller
who loses a namespace loses its conversations there too. A share link grants
its one conversation regardless. A ScheduledRun keeps running after its
creator loses the namespace: the controller runs it as itself and holds no
groups for the creator. Delete the ScheduledRun to stop it.

Listing the Sessions of every creator, and the Substrate system summary,
require an admin group. The list of watched namespaces shows each caller only
the namespaces it is granted.

Collection listings are narrowed with an `ANY_OF` scope on the `namespace`
attribute, holding the namespaces the caller's groups are granted. A caller
granted none gets a `NONE` scope. Substrate actor inventory is located by
atespace, which a namespace scope cannot describe, so only admin groups list it.
Calls the controller makes for itself, such as scheduled runs, carry a
`ControlPlaneSession` and are allowed.

## Token verification

`ProxyAuthenticator` decodes the forwarded JWT without verifying it, trusting
the proxy in front of the controller. A policy decides on groups in that token,
so any caller that can reach the controller directly, such as a workload in a
claim namespace, could claim an admin group. In `trusted-proxy` mode a policy
therefore requires `--oidc-issuer`: the controller then verifies each user
token's signature against the issuer's published keys, and its issuer,
audience, and expiry. Kubernetes service-account tokens are still verified by
TokenReview.

oauth2-proxy with `pass-authorization-header` forwards the ID token, whose
audience is the proxy's client ID. List that client ID, and the client ID of
any other client whose tokens the proxy accepts, in `--oidc-audience`.

## Reload

The controller checks the file at most every 10 seconds and reads it again
when its modification time or size has changed. Kubernetes replaces a mounted
ConfigMap's files rather than writing them in place, so a ConfigMap update takes
effect without a restart, after the kubelet syncs the volume. A file that fails
to read or parse at startup stops the controller. Later, the last valid policy
stays in force: a file that cannot be read is tried again at the next check,
and one that cannot be parsed is logged once and read again when it changes.

## Configuration

| Flag | Purpose |
| --- | --- |
| `--authorization-config` | Policy file. Empty keeps `NoopAuthorizer`. |
| `--oidc-issuer` | HTTPS issuer whose signature user tokens must carry. Requires `trusted-proxy` mode. |
| `--oidc-audience` | Comma-separated audiences a verified token may carry. |
| `--oidc-ca-file` | PEM bundle added to the system roots to reach the issuer. |

`--check-config` also validates the policy file and the flag combination.

With Helm, create a ConfigMap in the release namespace with an
`authorization.yaml` key and name it in `controller.authorization.configMap`.
The chart mounts it at `/etc/kagent/authorization` and passes the flags.

```yaml
config:
  server:
    auth:
      mode: trusted-proxy
controller:
  authorization:
    configMap: kagent-authorization
    oidc:
      issuer: https://id.example.com/realms/agents
      audiences: [kagent]
      # Optional ConfigMap with a PEM bundle for a private CA.
      caConfigMap: id-example-ca
      caKey: ca.crt
```
