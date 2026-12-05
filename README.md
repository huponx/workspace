# workspace

gRPC service that owns **workspaces**: the place several apps keep their data in. It is app-agnostic: `finance` is the
first consumer, `bill` can be the next (see "Adopting it from another app"). Nothing finance-specific lives here.

- A workspace is **personal** (exactly one per user, created on the first `ListWorkspaces`, never shared or deleted) or
  a **family** (any number of members, up to `WORKSPACE_MAX_MEMBERS`; a user can be in up to `WORKSPACE_MAX_FAMILIES`).
- Roles: **owner** (delete, transfer ownership, change roles), **admin** (invite members, remove members, rename),
  **member**. The owner cannot leave a family that has other members without transferring it first. A family whose last
  member left is deleted.
- Access is by membership. A caller who is not a member gets `NOT_FOUND`, the same as for an unknown id.

## Personal workspace, once

`workspace_workspaces.personal_owner_id` is set only for `kind = 'personal'` and has a unique index, so one personal
workspace per user is a fact of the database. `ListWorkspaces` creates it in one transaction with
`INSERT ... ON CONFLICT (personal_owner_id) WHERE kind = 'personal' DO NOTHING`, so two tabs or two replicas calling at
once both get the same workspace (`TestPersonalWorkspaceIsCreatedOnceUnderConcurrency`).

## Invitations

`CreateInvite` (owner or admin of a family; only the owner invites an admin) returns a link
`{WORKSPACE_WEB_ORIGIN}/join/<token>`, shown once; only the SHA-256 of the token is stored. Single use, expires after
`WORKSPACE_INVITE_TTL`, can be revoked and listed; at most `WORKSPACE_INVITES_PER_DAY` per workspace and day.

- **With an e-mail** the link is also sent through courier (event `workspace.invite`, templates `en` and `vi`), and the
  invitation can be accepted **only by the account that has that e-mail** (compared lower case). Anyone else, signed in
  or not, gets the same `NOT_FOUND` (`invite_unavailable`) as for an unknown or expired token, and the invitation stays
  pending, so nothing is told about who was invited. `Resend` gives it a new link (the old one stops working).
- **Without an e-mail** any signed-in user who has the link can accept it. Revoke covers a forwarded link.

The e-mail must be **verified**: identity's `email_verified` (the `email_verified_at` column, migration V55) is set when the owner uses a link sent to the
address (the welcome link or a password reset) to set the password, and for accounts that chose their own password before V55.
An account made by an administrator or set up with a password someone else chose stays unverified until then, and cannot accept
an invitation bound to its e-mail. The service reads the flag over gRPC (`GetUsers` of identity) to compare, to show members and to
refuse a disabled or deleted account. If identity ever lets the e-mail of an account change, it must clear the flag.

## Data ownership

The service owns the `workspace_*` tables (`workspace_workspaces`, `workspace_members`, `workspace_invites`, `workspace_limits`,
`workspace_user_limits`) and touches **no table of another service**; the database may be split per service. Everything it needs from
elsewhere is an RPC:

- **identity** (`GetUsers`, batch, cached `WORKSPACE_IDENTITY_CACHE_TTL`, default 30s): e-mail and name of members and limits, whether an
  account is live and verified (invitations), existence of a user before a limit is set. A user identity does not know, or that was
  deleted, is listed with an empty e-mail and name.
- **finance, billing, integration** (`ResetWorkspaceData` with `remove = true`): there is no foreign key from their tables to
  `workspace_workspaces` any more, so **deleting a workspace** (`DeleteWorkspace`, or the last member leaving) first asks
  integration, billing and finance (in that order) to delete their data of it, then deletes the row. A failing step ends the call and
  leaves the workspace in place; repeat it. It is refused while one of the three is not configured.
- **Directory for other services**: `GetWorkspaceInfo`, `ListWorkspaceMembers`, `IsWorkspaceMember`, `BatchGetWorkspaces`
  (permission `workspace:directory:read`, role `workspace_directory_reader`) give finance and billing the name, kind and members of a
  workspace without SQL on these tables.

### Deleting a user

identity deletes an account softly. The `purge-deleted-users` job (every `WORKSPACE_USER_PURGE_EVERY`, default 10m) lists the deleted
accounts this service has not marked (`ListDeletedUsers`, service name `workspace`), removes their data and calls `MarkUserPurged`:

- workspaces the user **owns** (family or personal) are deleted with the fan-out above (ownership cannot be handed over by a user who is gone);
- memberships elsewhere and `workspace_user_limits` rows are deleted; pending invitations the user created are revoked;
- `workspace_invites.used_by`, `workspace_user_limits.set_by`, `workspace_limits.updated_by` are set to NULL;
- `workspace_workspaces.created_by` and `workspace_invites.created_by` (NOT NULL) stay as opaque ids.

`workspace` must be in `IDENTITY_PURGE_SERVICES` of identity for the row of the user to be deleted after the grace period.

Roles of the service client `workspace-dev`: `user_directory` (identity `GetUsers`), `identity_user_purger`, and the `*_workspace_resetter`
roles (also used for the delete). Exchange policies `workspace-dev -> identity|finance|billing|integration` are needed.

## Settings

Environment variables, see `.env.example`: `WORKSPACE_ISSUER`, `WORKSPACE_JWKS_URL`, `WORKSPACE_AUTH_AUDIENCE`,
`WORKSPACE_WEB_ORIGIN` (required), `WORKSPACE_IDENTITY_*`, the optional `WORKSPACE_BILLING_ADDR` (+ `_INSECURE`, `_AUDIENCE`; guard that refuses `bills_must_transfer` when a member still owns shared bills or templates; fail-open) the optional `WORKSPACE_FINANCE_ADDR` and `WORKSPACE_INTEGRATION_ADDR` (+ `_INSECURE`, `_AUDIENCE`; with the billing address they enable `ResetWorkspace`, which clears the Finance, Billing and Integration data of a personal workspace, owner only, `confirm: "RESET"`; refused until all three are set) and `WORKSPACE_TOKEN_URL` / `WORKSPACE_CLIENT_*` (register the
permissions with identity), `WORKSPACE_COURIER_TARGET` / `WORKSPACE_COURIER_TOKEN_FILE` / `WORKSPACE_COURIER_INSECURE`,
`WORKSPACE_IDENTITY_CACHE_TTL`, `WORKSPACE_USER_PURGE_EVERY`, `WORKSPACE_INVITE_TTL`, `WORKSPACE_MAX_FAMILIES`, `WORKSPACE_MAX_MEMBERS`, `WORKSPACE_INVITES_PER_DAY`, plus the shared
`HOST`, `PORT`, `METRICS_ADDR`, `LOG_*`, `POSTGRES_*`.

## Adopting it from another app

1. Give every table of the app a `workspace_id uuid NOT NULL REFERENCES workspace_workspaces (id) ON DELETE CASCADE`
   (deleting a workspace then cleans the app's rows).
2. In the app service use `gocommon/workspaceclient`: `Require(ctx, workspaceID)` returns the role and kind of the
   caller (`NOT_FOUND` for a non-member) and caches it for a short time.
3. Add one token exchange policy `<app> -> workspace` in `mm-deploy` (identity.yaml).
4. In the web app wrap the tree in `WorkspaceProvider` (`@huponx/workspace-client`) and pass
   `<WorkspaceSwitcher />` as `sidebarTop` of the `AppShell`.

## Worker

The periodic jobs the API leaves to the background run **inside the workspace service** (`cmd/workspace`; there is no separate
worker to deploy). There are two jobs. **purge-deleted-users** is described under "Deleting a user". **purge-invites**: an invitation that is over (used, revoked or expired) is deleted
`WORKSPACE_INVITE_RETENTION` (default 30 days, at least 24h) after it ended, every `WORKSPACE_INVITE_PURGE_EVERY` (default 6h),
in batches; a pending invitation is never deleted. The jobs are idempotent, so several replicas are safe.

To add a job: write a `func(ctx) (count int64, err error)` (a store method) and append a `jobs.Job{Name, Every, Run}` to the list in
`cmd/workspace/main.go`. `internal/jobs` runs each in its own loop (first at start, then every interval) and logs a failure
or a panic without stopping the others. Every replica runs the jobs; they stop with the service on shutdown.

## Setup (one time)

Commands use the [GitHub CLI](https://cli.github.com) (`gh auth login` first, with admin rights on the repositories). Package visibility and access are set in the GitHub UI (package settings).

1. **Create the repository** `huponx/workspace` and push this folder (`git init`, `gh repo create huponx/workspace --private --source . --push`). Until `protogen` has a tag with the `workspace/v1` stubs, `go.mod` cannot resolve them: use the Go workspace of the monorepo (`go.work`), and pin the tag as soon as it exists (`go get github.com/huponx/protogen/go@<tag> && make tidy`).

2. **Publish `huponx/actions`**: merge it and make sure a release exists and the floating `v1` tag points to it (the workflows use `huponx/actions/...@v1`). Other repositories must be allowed to use its workflows:

   ```bash
   gh release list -R huponx/actions --limit 3                     # a release must exist
   gh api repos/huponx/actions/git/ref/tags/v1 --jq .object.sha    # v1 must exist
   # private repo only: share the actions with the other repositories of the owner
   gh api -X PUT repos/huponx/actions/actions/permissions/access -f access_level=user
   ```

3. **Token for `mm-deploy`**: `GITHUB_TOKEN` cannot open PRs in another repository. Pick one:

   ```bash
   # a) PAT (fine-grained, repository huponx/mm-deploy: Contents and Pull requests write)
   gh secret set BOT_TOKEN -R huponx/workspace                        # paste the token

   # b) GitHub App installed on mm-deploy (Contents and Pull requests write)
   gh variable set DEPLOY_APP_ID -R huponx/workspace --body "<app id>"
   gh secret set DEPLOY_APP_PRIVATE_KEY -R huponx/workspace < app-private-key.pem
   ```

   The App takes precedence when `DEPLOY_APP_ID` is set; without it `BOT_TOKEN` is used.

4. **Optional**: Slack notification of deployment PRs (set `slack-channel` in `ci.yaml`):

   ```bash
   gh secret set SLACK_WEBHOOK_URL -R huponx/workspace
   ```

5. **Workflow permissions** (packages and the staging pre-release need write):

   ```bash
   gh api -X PUT repos/huponx/workspace/actions/permissions/workflow \
     -f default_workflow_permissions=write -F can_approve_pull_request_reviews=false
   ```

6. **GHCR packages**: after the first `main` run the packages `workspace` and `charts/workspace` exist. Link each to the repository (package settings, "Manage Actions access", role Write) and give the ArgoCD clusters pull access (public, or an image pull secret and an OCI repository credential in each ArgoCD). `go-application` must be readable from `oci://ghcr.io/huponx/charts`.

   ```bash
   gh api "/user/packages?package_type=container" --jq '.[].name'   # list the packages (use /orgs/<org>/packages for an org)
   ```

7. **Branch rulesets** for `main` (PR required, squash only, required checks of the `pr` flow, no force push or deletion) and for `release*` (same checks, merge or squash). Merge the workflows to `main` first, while `main` is unprotected: status checks only show up in the ruleset picker after they have run once. The check names are `pr / contract`, `pr / lint-test` and `pr / build / build (workspace)`; confirm them with `gh pr checks <pr>` after the first PR run. The JSON of both rulesets and the commands to apply them are in [dictionary](../dictionary/README.md#setup-one-time) (step 7), with `workspace` instead of `dictionary`.

8. **Database**: run the migrations of `db-migration` up to `V53` (`workspace_workspaces`, `workspace_members`, `workspace_invites`) before the first deployment. The database user is the one of identity (`postgres-data-rw-credentials`); no new Secret is needed.

9. **Identity: the client, the policies and the permissions.**
   - The OAuth client `workspace` (confidential, resource `workspace`, role `service_registrar`, grant `client_credentials`) and the exchange policies `gatekeeper -> workspace` (max depth 1), `finance -> workspace` (max depth 2) and `workspace -> identity` (max depth 1) are in the `SETUP_CONFIG` of `mm-deploy` `applications/<env>/identity.yaml`. The setup Job only adds policies: switch `setup.enabled` on for one sync, then off again. Every app that adopts workspaces needs its own `<app> -> workspace` policy.
   - Its secret is the Secret `workspace-client` (key `secret`), created by `make identity-secrets` in `mm-ansible` (`k8s_secrets`), and mounted as `WORKSPACE_CLIENT_SECRET`.
   - At start workspace registers its permissions (`workspace:workspace:read`, `workspace:workspace:write`) with identity; give them to the roles of the users. Until identity has them the pod is not ready.

10. **TLS, courier and the periodic jobs**:
    - the certificate of the gRPC port is `mm-deploy/infra-services/<env>/certificates/workspace.yaml` (Secret `workspace-grpc-tls`; apply it before the first sync);
    - the e-mail of an invitation goes through courier: add `system:serviceaccount:application:workspace` to `COURIER_AUTH_ALLOWED` in `applications/<env>/courier.yaml` (deploy courier first); without `WORKSPACE_COURIER_TARGET` invitations are created but not sent;
    - `WORKSPACE_WEB_ORIGIN` is the origin of the money app (the link of an invitation is `<origin>/join/<token>`);
    - the cleanup of old invitations runs inside the service (no separate worker to deploy): `WORKSPACE_INVITE_RETENTION` and `WORKSPACE_INVITE_PURGE_EVERY` are optional.

11. **`mm-deploy`**:

    ```bash
    gh repo edit huponx/mm-deploy --enable-auto-merge --delete-branch-on-merge
    gh label create automerge -R huponx/mm-deploy --color 0E8A16 --description "Merge automatically when checks pass" || true
    ```

    - required checks on `main`: `ci`, `diff`, `cve`, `pr-title`;
    - `applications/<env>/workspace.yaml` exists with the placeholder `targetRevision: "0.0.0"`: set it to the version published by the first run of the `main` flow (later versions come from the deployment PRs); check `WORKSPACE_ISSUER` and the database settings.

12. **gatekeeper and the web apps**: the routes `/api/workspaces/...` and the upstream `workspace` are part of the gatekeeper release (`gatekeeper/routes.yaml`). Release `workspace` before `finance` (finance asks it who belongs to a workspace) and before `gatekeeper`.

13. **Environments**: staging is `enabled: false` in `.github/config/ci.yaml`; remove that line once its ArgoCD and `applications/staging` exist. For production add `reviewers` and keep `automerge` off.

14. **Verify**:

    ```bash
    gh secret list -R huponx/workspace && gh variable list -R huponx/workspace
    gh run list -R huponx/workspace --workflow main.yml --limit 1     # after a merge into main
    gh pr list -R huponx/mm-deploy --label automerge                  # the dev deployment PR
    kubectl -n application get pods -l app.kubernetes.io/name=workspace
    ```

## Development

```sh
make test      # WORKSPACE_TEST_POSTGRES_URL=$(TEST_DB): the database tests need db-migration at V53 or later
make run      # the service and its periodic jobs
```

The tests create their own users and delete everything they made. The CI workflows in `.github/` are inert until this
folder is a repository of its own.

## Limit of workspaces per user

`WORKSPACE_MAX_FAMILIES` is only the start-up value. An administrator sets one limit for everybody (`workspace_limits`) and
one per user (`workspace_user_limits`) in the admin app (page Money); the limit in effect is the user's own, else the one for
everybody, else the start-up value (`gocommon/limits`). It is read in the same transaction as the count (creating a workspace
and accepting an invitation); a lower limit never removes a workspace a user is in. Permissions: `workspace:limits:read`/`write`.
