# apps
> skill: lark-apps

## +features
Use when choosing between PostgreSQL (database) and Base (larkbase) for an app, or checking an earlier enable operation.

### Tips
- Match each feature by name. enabled=true reports the server-side switch.
- After enabling a database capability for local development, run [[+env-pull]] and restart the local dev process. In a Miaoda sandbox, the platform applies the change.

### Examples
**List the app's features**
```bash
lark-cli apps +features --app-id <app_id>
```

**Check an earlier enable operation**
```bash
lark-cli apps +features --app-id <app_id> --operation-ref b3d93913-e777-4968-a00c-afd0a1c7ce44
```

**Preview the feature lookup**
```bash
lark-cli apps +features --app-id <app_id> --dry-run --as user
```

### Skills
- lark-apps/references/lark-apps-features.md

## +feature-enable
Use when the app needs capabilities reported as disabled by [[+features]].

### Tips
- Pass the target names exactly as returned by [[+features]]. A batch uses one operation and one idempotency key for the selected set.
- Read the linked feature guide for the workflow after enabling the selected capability.
- If the outcome is unknown, preserve the original idempotent_key and follow the hint to query or resume that operation; do not request another enable with a new key.

### Examples
**Preview enabling Base for an app**
```bash
lark-cli apps +feature-enable --feature larkbase --app-id <app_id> --dry-run --as user
```

**Preview opening PostgreSQL and Base together**
```bash
lark-cli apps +feature-enable --feature database,larkbase --app-id <app_id> --dry-run --as user
```

### Skills
- lark-apps/references/lark-apps-features.md

## +db-base-list
Use when inspecting the app's current Base and table bindings, rather than discovering every Base in the tenant.

### Tips
- Returns the complete binding tree without pagination.

### Examples
**Preview the binding lookup**
```bash
lark-cli apps +db-base-list --app-id <app_id> --dry-run --as user
```

### Skills
- lark-apps/references/lark-apps-db-base.md

## +db-base-create
Use when the app needs a new empty Base, rather than a relationship to an existing one.

### Prerequisites
- Enable larkbase first; the backend validates this prerequisite.
- The caller must be the app Owner. The backend grants access to the current app Owner and decides the permission level.

### Tips
- If bound=false returns with base_token and default_table_id, preserve them; this does not prove Owner authorization has completed.
- Use [[+db-base-bind]] to recover only when the backend explicitly confirms that only binding failed. Do not create another Base.
- If Owner authorization failed or the failure stage is unclear, preserve the IDs and error, then stop until the backend recovery contract is specified.

### Examples
**Preview creating and binding a new Base**
```bash
lark-cli apps +db-base-create --app-id <app_id> --name "Customer data" --dry-run --as user
```

### Skills
- lark-apps/references/lark-apps-db-base.md

## +db-base-bind
Use when adding specific existing Base tables to an app's data sources.

### Prerequisites
- Enable larkbase first; the backend validates this prerequisite.
- Select the exact Base and table IDs; use the IDs returned by [[+db-base-list]] when available.

### Tips
- Changes only remote relationships.
- result.changed=true records a committed change even when result.error is present; inspect [[+db-base-list]] before retrying.

### Examples
**Preview adding one table binding**
```bash
lark-cli apps +db-base-bind --app-id <app_id> --base-token <base_token> --table-ids <table_id> --dry-run --as user
```

### Skills
- lark-apps/references/lark-apps-db-base.md

## +db-base-unbind
Use when an app should stop accessing selected Base tables or an entire bound Base.

### Prerequisites
- Confirm the exact binding scope and the effect on app access before execution.

### Tips
- Changes only remote relationships; it does not delete the Base, tables, or their data.
- result.changed=true records a committed change even when result.error is present; inspect [[+db-base-list]] before retrying.

### Examples
**Preview removing an entire Base relationship**
```bash
lark-cli apps +db-base-unbind --app-id <app_id> --base-token <base_token> --whole-base --dry-run --as user
```

### Skills
- lark-apps/references/lark-apps-db-base.md

## +db-base-table-get
Use before writing Base SQL when you need the column identifiers and types of specific tables.

### Prerequisites
- Select tables from the same Base in [[+db-base-list]].

### Tips
- A failure on any requested table fails the entire batch.

### Examples
**Preview a query for two table definitions**
```bash
lark-cli apps +db-base-table-get --app-id <app_id> --base-token <base_token> --table-ids <table_id_1>,<table_id_2> --dry-run --as user
```

### Skills
- lark-apps/references/lark-apps-db-base.md

## +db-base-execute
Use when querying or changing app-bound Base data through Base SQL.

### Tips
- SQL uses the Base token as its schema; the server enforces the app's active bindings and user permissions.
- Each results[].data remains a string; do not apply the PostgreSQL result parser or PG schema templates.
- A partial failure preserves the committed result prefix and the zero-based error_statement_index. Do not replay the whole SQL batch; an individual result error may also follow a committed statement.

### Examples
**Preview a Base SQL query**
```bash
lark-cli apps +db-base-execute --app-id <app_id> --sql 'SELECT 1' --dry-run --as user
```

### Skills
- lark-apps/references/lark-apps-db-base.md
