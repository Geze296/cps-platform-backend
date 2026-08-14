# CPS Backend in Go — scoped build plan

Based on the Central Portal Services PRD (Eaglelion / CBE, v1.0, Dec 2025).

---

## 0. Read this first: scope reality

The PRD describes ~20 feature modules, 4 external system integrations (ERP, SSO/Empower ID,
CBS, IPS), a full RBAC engine, a multi-level approval workflow, and an audit subsystem.
That is a multi-team, multi-quarter product. Trying to build all of it solo as a learning
project ends in an abandoned repo in three weeks.

But there is good news, and it's the key insight in the whole document:

> **Almost every module in this PRD is the same feature wearing a different hat.**

Look at Financial Institutions, Airtime Providers, Mini App Merchants, Donation Categories,
Customer Segments, Service Fees, Adverts, Job Titles, Roles. Every single one is:

1. A Maker submits a create / update / disable request
2. It enters a pending state
3. One or more Checkers approve or reject it, possibly in a configured sequence
4. On final approval the change is applied to the real table
5. An Auditor can later mark it Checked or Wrong with a remark
6. Every step is written to an immutable audit log

So the actual system is **one workflow engine plus N thin domain modules**. If you build the
engine well, adding "Airtime Providers" becomes ~100 lines. If you build it badly, you write
the same approval logic 20 times and drown.

**That's what we build: the spine.** RBAC → Maker-Checker workflow → Audit, plus 3 domain
modules wired through it to prove the abstraction holds.

---

## 1. What's in and what's out

### In scope
- Authentication: backup login (User ID + password + OTP), SSO behind a stubbed interface
- User Management (ERP sync + manual fallback)
- RBAC: Roles, Job Titles, job-title → role mapping, access cards/permissions
- Service Configuration: per-action authorization levels, maker/checker/auditor role assignment
- **The Maker-Checker workflow engine** ← the heart
- Maker self-cancel
- Authorization inbox (Checker view: pending → approve/reject)
- Audit log + Auditor verification (Checked / Wrong + remark)
- 3 domain modules through the engine: **Financial Institutions**, **Airtime Providers**,
  **Customer Segments**
- ERP sync worker with retry queue (the PRD explicitly asks for this)
- Notification dispatch (OTP + email) via an outbox

### Out of scope — stub behind an interface, do not integrate
- Empower ID / SSO → `IdentityProvider` interface, fake implementation returning a signed test token
- ERP → `ERPClient` interface, fake implementation reading from a JSON fixture
- CBS (core banking) → `CoreBankingClient` interface, fake account lookup
- SMS/email gateway → `Notifier` interface, console + file implementations
- Every Super App consumer feature: Donation, Sitota, Mini Apps, Budget, Adverts, CBE Media,
  Merchants, App Version Control, Customer Feedback
- Media/file storage (add local disk later if you want)
- Any frontend

Stubbing behind interfaces is not a cop-out — it's the correct architecture. The real system
should be testable without a live core banking connection, and that's exactly why these are
interfaces in the first place.

### Hard rules
- **Never put real bank or customer data in this repo.** Seed everything with generated fakes.
- The PRD's Backup Access section describes storing passwords synchronized from ERP/SSO. Don't
  do that. Store only a **bcrypt/argon2 hash of a CPS-local backup password** that the user sets
  themselves after OTP verification. The PRD itself lists "Credential Exposure Risk" as a
  negative aspect of the sync approach — you're resolving it in the safe direction.
- OTPs: store hashes, not plaintext. Enforce expiry + attempt limits + single use.

---

## 2. The core abstraction

Everything hinges on this. Read it twice.

```go
// An action is a request to change something, awaiting approval.
type Action struct {
    ID          uuid.UUID
    Ref         string          // 20260803000147 — YYYYMMDD + sequence
    Code        ActionCode      // "FINANCIAL_INSTITUTION.CREATE"
    Portal      Portal          // CPS | BPS
    MakerID     uuid.UUID
    Payload     json.RawMessage // the domain-specific body
    Status      ActionStatus
    CurrentLevel int            // which approval level we're waiting on
}

// Every domain module implements this and registers itself at startup.
type Handler interface {
    Code() ActionCode
    Validate(ctx context.Context, payload json.RawMessage) error
    Describe(payload json.RawMessage) (before, after any, err error) // for the checker's UI
    Apply(ctx context.Context, tx Tx, payload json.RawMessage) error // runs on final approval
}

type Registry struct { handlers map[ActionCode]Handler }
```

And because writing `json.Unmarshal` boilerplate in 20 handlers is miserable, generics:

```go
type TypedHandler[T any] struct {
    code     ActionCode
    validate func(context.Context, T) error
    apply    func(context.Context, Tx, T) error
}

func (h TypedHandler[T]) Validate(ctx context.Context, raw json.RawMessage) error {
    var payload T
    if err := json.Unmarshal(raw, &payload); err != nil {
        return fmt.Errorf("%w: %v", ErrInvalidPayload, err)
    }
    return h.validate(ctx, payload)
}
```

Registering Financial Institutions then looks like:

```go
registry.Register(workflow.NewTypedHandler(
    "FINANCIAL_INSTITUTION.CREATE",
    fiSvc.ValidateCreate,
    fiSvc.ApplyCreate,
))
```

That's the payoff. Every new module is three lines and a struct.

### The state machine

```
                    ┌──────────────────────┐
   Maker submits ──▶│  PENDING_APPROVAL    │
                    │  (level = 1)         │
                    └──┬────────┬───────┬──┘
       maker cancels   │        │       │  checker at level N approves
              ┌────────┘        │       └──────────┐
              ▼                 │ checker rejects  ▼
     ┌────────────────┐         ▼            level < max?
     │ CANCELLED      │  ┌────────────┐      ├─ yes → level++, stay PENDING
     └────────────────┘  │  REJECTED  │      └─ no  → APPLIED (or FAILED)
                         └────────────┘
```

Invariants you must enforce and test:
- A maker cannot approve their own action.
- A role may act as maker **or** checker on a given action code, never both (PRD requirement).
- Level N+1 cannot approve before level N.
- The same checker cannot approve twice on different levels.
- Rejection requires a reason. Cancellation requires a reason.
- `Apply` and the status transition happen in **one database transaction**. If `Apply` fails,
  the whole thing rolls back and the action goes to `FAILED`, not silently `APPROVED`.
- A maker-only action (`maker_only = true`) applies immediately on submit, no checker.

---

## 3. Data model

```sql
-- identity
users(id, external_user_id UNIQUE, full_name, email, phone, department,
      branch_code, job_title_id, portal, status, source /*ERP|MANUAL*/,
      created_at, updated_at)

backup_credentials(user_id PK, password_hash, setup_completed_at,
                   last_changed_at, failed_attempts, locked_until)

password_history(user_id, password_hash, created_at)   -- for "not matching recent history"

otp_challenges(id, user_id, purpose /*BACKUP_SETUP|BACKUP_RESET|LOGIN*/,
               code_hash, expires_at, attempts, consumed_at)

magic_links(id, user_id, token_hash, purpose, expires_at, consumed_at)

-- rbac
roles(id, code UNIQUE, name UNIQUE, description, status)
access_cards(code PK, name)                    -- menu/module identifiers
role_access_cards(role_id, card_code)
job_titles(id, title UNIQUE, role_id, status)  -- must exactly match ERP string
user_roles(user_id, role_id)                   -- derived from job title, overridable

-- workflow configuration
action_configs(id, action_code UNIQUE, portal, auth_levels, maker_only, status)
action_config_makers(action_config_id, role_id)
action_config_checkers(action_config_id, level, role_id)
action_config_auditors(action_config_id, role_id)

-- workflow runtime
actions(id, action_ref UNIQUE, action_code, portal, maker_id, payload JSONB,
        status, current_level, failure_reason, created_at, updated_at)
action_approvals(id, action_id, level, checker_id, decision, reason, decided_at)

-- audit
audit_logs(id, actor_id, action_ref, event, entity, entity_id,
           before JSONB, after JSONB, ip, user_agent, occurred_at)
audit_verifications(id, action_id, auditor_id, verdict /*CHECKED|WRONG*/,
                    remark, verified_at)

-- async
outbox(id, topic, payload JSONB, status, attempts, next_attempt_at,
       last_error, created_at)
sync_jobs(id, kind, payload JSONB, status, attempts, next_attempt_at, last_error)

-- domain modules (the easy part)
financial_institutions(id, name, code UNIQUE, type /*BANK|WALLET|MFI*/,
                       category /*IPS|WALLET*/, logo_url, send_types TEXT[], status)
airtime_providers(id, name, code UNIQUE, logo_url, status)
customer_roles(id, name UNIQUE, status)
database_keys(id, customer_role_id, sub_segment, grp, segment, status)
```

Indexes to think about: `actions(status, action_code, current_level)`,
`action_approvals(action_id, level)`, `audit_logs(action_ref)`, `outbox(status, next_attempt_at)`.

---

## 4. API surface (trimmed)

```
POST   /v1/auth/sso/callback              stubbed SSO handshake → session
POST   /v1/auth/backup/initiate           {user_id} → sends OTP / magic link
POST   /v1/auth/backup/verify-otp         {user_id, otp} → setup token
POST   /v1/auth/backup/set-password       first-time setup
POST   /v1/auth/backup/login              {user_id, password}
POST   /v1/auth/backup/reset              forgot-password flow
POST   /v1/me/backup-password             change password (authenticated)
GET    /v1/me                             profile + roles + access cards

# admin
GET    /v1/users            POST /v1/users          PATCH /v1/users/{id}
POST   /v1/users/{id}/deactivate
GET    /v1/roles            POST /v1/roles          PATCH /v1/roles/{id}
GET    /v1/job-titles       POST /v1/job-titles     PATCH /v1/job-titles/{id}
GET    /v1/action-configs   PUT  /v1/action-configs/{code}

# domain modules — note they all look identical
GET    /v1/financial-institutions   POST /v1/financial-institutions
PATCH  /v1/financial-institutions/{id}   POST /v1/financial-institutions/{id}/status
GET    /v1/airtime-providers        POST /v1/airtime-providers/{id}/status
GET    /v1/customer-segments/roles  POST /v1/customer-segments/roles
GET    /v1/customer-segments/keys   POST /v1/customer-segments/keys

# workflow
GET    /v1/actions?tab=pending|cancelled|awaiting-approval|completed
GET    /v1/actions/{ref}
POST   /v1/actions/{ref}/cancel      {reason}      maker only, own actions
POST   /v1/actions/{ref}/approve                   checker at current level
POST   /v1/actions/{ref}/reject      {reason}

# audit
GET    /v1/audit/actions?date=&maker=&checker=&action_code=
POST   /v1/audit/actions/{ref}/verify  {verdict, remark}

GET    /healthz   GET /readyz
```

Note the shape: `POST /v1/financial-institutions` does **not** create a financial institution.
It creates an `action` with code `FINANCIAL_INSTITUTION.CREATE`. The institution appears only
after final approval. Get that mental model right early — it's the thing juniors get wrong on
this kind of system.

---

## 5. Folder structure

```
cps/
├── cmd/
│   ├── api/main.go
│   └── worker/main.go          # optional: run workers separately later
├── internal/
│   ├── config/
│   ├── domain/                 # entities, enums, errors. imports nothing internal.
│   ├── workflow/               # ★ registry, engine, state machine, action refs
│   ├── rbac/                   # role resolution, permission checks
│   ├── auth/                   # otp, password policy, tokens, backup flow
│   ├── modules/
│   │   ├── finstitution/
│   │   ├── airtime/
│   │   └── segment/
│   ├── users/
│   ├── audit/
│   ├── sync/                   # ERP sync worker + retry queue
│   ├── outbox/                 # dispatcher + backoff
│   ├── external/
│   │   ├── erp/                # interface + fake + (later) http impl
│   │   ├── cbs/
│   │   ├── sso/
│   │   └── notify/
│   ├── store/postgres/
│   ├── api/{router,handlers,middleware,response}/
│   └── platform/               # logger, db, txmanager, ids
├── migrations/
├── testdata/
└── docker-compose.yml
```

Dependency rule: `domain` ← everything. `workflow` knows nothing about `finstitution`;
`finstitution` registers itself into `workflow`. If `workflow` ever imports a module package,
you've inverted the dependency and the design is broken.

---

## 6. Roadmap

### Phase 0 — Skeleton
chi router, config from env, `log/slog`, `/healthz`, graceful shutdown.
*Concepts:* modules, structs, `http.Server`, `signal.NotifyContext`, `Shutdown(ctx)`.
**Done when:** Ctrl+C drains in-flight requests and exits 0.

---

### Phase 1 — Domain & workflow engine, in memory
No database yet. Define `Action`, `ActionStatus`, the `Handler` interface, the `Registry`,
and the state machine as pure functions. Write one fake handler. Test the transitions
exhaustively.

*Concepts:* interfaces, sentinel errors + `errors.Is`/`As`, generics (`TypedHandler[T]`),
`json.RawMessage`, table-driven tests, pure-function design.
**Done when:** every invariant in §2 has a passing test and there is still zero SQL in the repo.
This is the most valuable phase in the project — do not rush it.

---

### Phase 2 — Postgres + users + RBAC
Migrations, `pgxpool`, repositories, a `TxManager` so services can run multi-table work
atomically. Users, roles, job titles, role→access-card mapping.

*Concepts:* `pgxpool`, `context` on every query, `pgx.ErrNoRows` → domain error mapping,
transactions with proper rollback, JSONB scanning, `TEXT[]` handling, migrations.
**Done when:** the workflow engine from Phase 1 runs unchanged against a real DB.

---

### Phase 3 — Auth & permission middleware
Backup login: OTP issue/verify (hashed, expiring, rate-limited), first-time password setup,
login, reset, change. Password policy as a configurable rule (length + history + expiry — the
PRD's Rule Engine). Session/JWT. `RequireCard("RBAC_ROLES")` middleware. Lockout after N failures.

*Concepts:* higher-order middleware, typed unexported context keys, argon2/bcrypt,
constant-time comparison, rate limiting, closures.
**Done when:** a user with no matching access card gets 403; a user touching another user's
action gets 404; five bad passwords locks the account.

---

### Phase 4 — Wire the domain modules ⭐
Financial Institutions, Airtime Providers, Customer Segments — each as a handler registered
into the engine. Plus the checker inbox endpoints and maker self-cancel.

*Concepts:* interface composition, dependency injection by hand (no framework), the
apply-in-transaction pattern, optimistic concurrency (two checkers clicking approve at once —
handle it), integration tests.
**Done when:** you add the third module in under an hour and it needs zero changes to
`internal/workflow`. If it doesn't, the abstraction is wrong — fix it now, not later.

---

### Phase 5 — Concurrency: sync worker + outbox
The ERP sync worker: poll/receive user records, upsert, map job titles to roles, and on failure
push to `sync_jobs` with exponential backoff and a max-attempts alert. The outbox dispatcher:
a pool of goroutines draining pending notifications with retry and jitter.

*Concepts:* goroutines, buffered/directional channels, `select` with `ctx.Done()`,
`sync.WaitGroup`, `time.Ticker`, `errgroup`, exponential backoff + jitter, idempotency keys,
`SELECT ... FOR UPDATE SKIP LOCKED` for safe multi-worker claiming, `-race`.
**Done when:** two worker instances against one database never process the same job twice,
and `go test -race ./...` is clean.

---

### Phase 6 — Audit
Append-only audit log written inside the same transaction as every state change (never after —
think about why). Before/after diffs. Auditor verification endpoints. Customer suspend flow.

*Concepts:* JSONB diffing, append-only table design (revoke UPDATE/DELETE at the DB role
level), reflection or code-gen for diffs, time-window queries.
**Done when:** you can reconstruct who changed what, when, and who approved it, for any record.

---

### Phase 7 — Hardening
Docker multi-stage build, compose, Makefile, CI (vet, golangci-lint, `test -race`),
integration tests with testcontainers, request IDs threaded through logs, `/metrics`, pprof.

---

## 7. Honest trade-off vs. the uptime project

The uptime monitor was concurrency-first: you couldn't build it without goroutines. CPS is
**design-first**: the hard part is the abstraction in §2, not the concurrency. Phase 5 gets you
real concurrent work, but it's a smaller slice of the whole.

What you gain instead: this is a real system from a real PRD, it's directly portfolio- and
job-relevant, and workflow-engine design is a more transferable senior skill than worker pools.

Both are good. You picked this one — it's a legitimate choice, just go in knowing that you'll
need to be deliberate about Phase 5 rather than getting concurrency for free.

---

## 8. How we work

Same as before: you write the code, I review. Tell me the phase, paste what you have, and ask
about concepts before asking for fixes.

Phase 1 is the phase that determines whether this project succeeds. Budget real time for it.
