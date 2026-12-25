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
# Groups granted each namespace.
namespaces:
  # A list: these groups may take every action in the namespace.
  team-a:
    - /projects/team-a/roles/owner
    - /projects/team-a/roles/editor
  # Two lists: the second names groups that may use agents and change nothing.
  team-b:
    change:
      - /projects/team-b/roles/owner
      - /projects/team-b/roles/editor
    use:
      - /projects/team-b/roles/viewer
```

A plain list means the same as `change` alone, so a file written before `use`
existed keeps its meaning. A group in `change` may also use agents, and does
not need to be in both lists. A controller older than the two lists refuses a
file that has them, so update the controller first.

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
| In a group that may change the namespace | Allowed | Allowed | Denied |
| In a group that may only use the namespace | Use only | Use only | Denied |
| In a group granted another namespace | Denied | As that group | Denied |
| In no granted group | Denied | Denied | Denied |

A namespace missing from the policy, such as the controller's own, is open only
to admin groups.

### What use is

Use is a fixed list in the authorizer. Every action that is not on it is a
change, so an action that kagent gains later is closed to these groups until
someone adds it to the list:

- Read and list Agents, and the AgentTemplates and Harnesses that Agents are
  made of.
- Read and list the granted namespaces.
- Create, read, list, and continue one's own Sessions. To continue includes to
  rename, cancel, and revert a conversation, and to answer when a tool waits for
  approval. Leave a group out of `use` if it must not approve tool calls.

Everything else is refused: to create, update, or delete an Agent or another
resource, to call a tool of a tool server directly, to read model
configurations, to delete or share a conversation, to register a callback (an
A2A push notification) for one, and to use Checkpoints, Sandboxes, Memory, and
ScheduledRuns. An agent still uses its own tools and memory in a conversation.
The UI does not hide these actions. They answer with a refusal.

Checkpoints, Sandboxes, and Memory have no namespace that the authorizer sees. A
caller who may change one namespace and only use another can therefore manage
their own records of these kinds for both. A share link, a callback, and a
ScheduledRun are checked with the Agent's namespace.

Sessions and the other records in the middle column have no namespace of
their own; the store keeps each creator's records apart. Creating a Session
requires the target Agent's namespace, and a stored Session is checked again
with its Agent's namespace when it is read, continued, or listed, so a caller
who loses a namespace loses its conversations there too. A share link grants
its one conversation regardless. A ScheduledRun keeps running after its
creator loses the namespace or may only use it: the controller runs it as itself and holds no
groups for the creator. Delete the ScheduledRun to stop it.

Listing the Sessions of every creator, and the Substrate system summary,
require an admin group. The list of watched namespaces shows each caller only
the namespaces it is granted.

Collection listings are narrowed with an `ANY_OF` scope on the `namespace`
attribute, holding the namespaces the caller's groups are granted. A caller
granted none gets a `NONE` scope. For an action that is not use, the scope holds
only the namespaces that the caller may change. Substrate actor inventory is located by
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

## Namespaces added while the controller runs

`kubernetes.watchNamespaces` is fixed when the controller starts. A platform
that gives agents to new teams can name more namespaces in a second file, which
the controller follows while it runs:

```yaml
namespaces:
  team-b:
    - /projects/team-b/roles/owner
  team-c: []
  team-d:
    change: [/projects/team-d/roles/owner]
    use: [/projects/team-d/roles/viewer]
```

Each key is a namespace to watch, and its value is a list or the two lists, as in
the policy file. The groups are added to the policy file's grants. The file has no
`adminGroups`, so its writer cannot grant more than the namespaces it adds.
Without a policy file the groups have no effect.

The writer of the file prepares a namespace first: the controller's ServiceAccount
needs a RoleBinding there with the rights the chart's Roles give. Add the
namespace to the file after the RoleBinding, and remove the RoleBinding after the
namespace is off the file.

- **Adding.** Before it starts the watches the controller checks that it may list
  and watch each kind. A namespace where it may not is logged and tried again
  every few seconds, and holds up no other namespace. The objects appear together
  after the first full list, Agents last.
- **Removing.** A namespace that holds Agents or SandboxTemplates stays watched
  until they are gone, so that their cleanup completes. The groups lose their
  grant at once. If the controller's rights there are gone, it stops the watches
  without treating the objects as deleted.
- **An absent or damaged file.** A file that is absent at startup is an empty
  list. Later, a file that disappears or does not parse leaves the last valid
  list in force.

With leader election on, a lost lease restarts the controller and cuts its open
requests. With one replica, set `config.kubernetes.leaderElection` to `false`.

## Configuration

| Flag | Purpose |
| --- | --- |
| `--authorization-config` | Policy file. Empty keeps `NoopAuthorizer`. |
| `--namespaces-file` | File of more namespaces to watch, with their groups. Requires `kubernetes.watchNamespaces`. |
| `--oidc-issuer` | HTTPS issuer whose signature user tokens must carry. Requires `trusted-proxy` mode. |
| `--oidc-audience` | Comma-separated audiences a verified token may carry. |
| `--oidc-ca-file` | PEM bundle added to the system roots to reach the issuer. |

`--check-config` also validates the policy file and the flag combination.

With Helm, create a ConfigMap in the release namespace with an
`authorization.yaml` key and name it in `controller.authorization.configMap`.
The chart mounts it at `/etc/kagent/authorization` and passes the flags. Name the
ConfigMap of added namespaces, with a `namespaces.yaml` key, in
`controller.namespacesConfigMap`; the chart mounts it at `/etc/kagent/namespaces`.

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
