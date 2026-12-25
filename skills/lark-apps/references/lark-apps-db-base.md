# apps Base 数据源

用于把 Base 作为妙搭应用数据源：列出绑定、新建并绑定空白 Base、增量绑定表、解绑，以及执行 Base SQL。把 Base 数据复制到应用 PostgreSQL 数据库是另一条路径，见 [`lark-apps-db.md`](lark-apps-db.md) 的 Base 数据同步；独立操作多维表格走 [`lark-base`](../../lark-base/SKILL.md)。命令事实查对应 `--help` / `schema`。

这些命令支持用户和 Agent Employee，均使用 `--as user`。写操作前用 `--dry-run` 核对目标和请求内容。

## 开通与本地开发

1. 用 `+features --app-id <app_id>` 按 `name` 区分：`database` 是 PostgreSQL，`larkbase` 是 Base；分别读取各自的 `enabled`，不要按列表顺序或“任意数据库已开启”判断。确认用户需要 Base 后，只为列出且未开启的 `larkbase` 使用 `+feature-enable --feature larkbase`，复用 [`lark-apps-features.md`](lark-apps-features.md) 的同 key 查询/恢复流程。
2. 必须先开通 `larkbase` 才能 create / bind，前置条件由后端校验。Base 不走 PostgreSQL 的 `+db-env-create`。
3. 开通成功后，本地项目执行 `+env-pull`，停掉并重启完整开发进程；CLI 不自动拉环境变量或重启。`MIAODA_DATASOURCE_CONF` 是 workspace / engine 配置，不是绑定表清单。
4. 创建或绑定关系变化后，先读取项目 `.agents/skills/` 中匹配的 Base 领域 Skill，按项目已有 Base schema 生成工具刷新类型/模型，再按项目要求验证读写。生成工具的发布版本尚未确认，以项目锁定版本和指引为准；缺少工具时报告缺项，不自行运行最新版 `npx`。不要因每次 bind / unbind 都强制 `+env-pull`。

```bash
lark-cli apps +feature-enable --feature larkbase --app-id <app_id> --dry-run --as user
```

## 创建与绑定

- `+db-base-list` 返回应用已绑定的 Base 与表的完整树，不是租户全部 Base 的发现入口，也不分页。使用返回的 `base_token` / `table_id`，不要把表名或妙搭 `app_id` 当成它们。
- `+db-base-create` 仅应用 Owner 可调用：新建空白 Base 并绑定，同时由后端为当前应用 Owner 扩权；具体权限由后端决定，CLI 没有扩权 flag。Owner 扩权失败的返回与恢复契约尚未确定；遇到该失败时保留已知资源和错误，报告后停止，不猜测授权结果或自行补授权。
- create 已返回 `base_token` / `default_table_id` 且 `bound=false` 时，Base 已创建，但不能据此证明 Owner 授权已完成。保留这两个 ID；只有后端明确确认“只有绑定失败”时，才用 `+db-base-bind` 补绑该表。Owner 授权失败或阶段不明时，保留 ID 与错误后停止，等待后端明确恢复契约；不要重跑 create 生成另一个 Base。
- `+db-base-bind` 增量绑定明确的表集合；`+db-base-unbind` 解除指定表或整个 Base 的应用关系，不删除 Base 或表数据。两者只改远端关系，不修改本地工程。
- 上游 API 报错且仍返回已提交结果时，CLI 在完整结果中附带 `api_error`，保留原错误的分类、数字 code 和 log_id。
- bind / unbind 响应的 `result.changed=true` 表明关系已提交，即使同时有 `result.error` 也应先 `+db-base-list` 复查，再处理后续失败；不要盲目重放写入。
- create、bind、unbind 都需用户授权；真实执行需要 `--yes`，dry-run 不需要。解绑前说明应用可能失去对这些表的访问，并确认范围。

```bash
lark-cli apps +db-base-list --app-id <app_id> --dry-run --as user
lark-cli apps +db-base-create --app-id <app_id> --name "客户数据" --dry-run --as user
lark-cli apps +db-base-bind --app-id <app_id> --base-token <base_token> --table-ids <table_id> --dry-run --as user
lark-cli apps +db-base-unbind --app-id <app_id> --base-token <base_token> --whole-base --dry-run --as user
```

## Base SQL

写 SQL 前需要确认列标识或类型时，先用 `+db-base-list` 选出同一 Base 下的表，再用 `+db-base-table-get` 查建表语句。以返回的 DDL 为准。

SQL 中以 `base_token` 作 schema 定位 Base，表标识和可用语法以项目 Base 领域指引为准；服务端依据当前应用的活动绑定与用户身份执行权限检查。`+db-base-execute` 不接受额外的 `--base-token`、`--environment` 或事务 flag。不要套用 [`PostgreSQL SQL 规范`](lark-apps-db-execute.md) 的审计列、policy 或事务模板。

查询 Base 的行级权限（RLS）时，先确认项目提供的 Base 权限查询入口。避免照搬 PostgreSQL 的 `pg_policy` 查询模板，其中的 `::regclass` 和 `::regrole[]` 转换在 Base SQL 中会报 `SQL_UNSUPPORTED_SYNTAX`（`SQLSTATE 0A000`）。

与 PG 命令一样可用内联 SQL、工作目录内相对路径 `--file` 或 `--sql -` 读取 stdin；真实执行一律需要 `--yes`。涉及删除、数据丢失或难以撤回的操作，先 dry-run 展示影响并取得明确确认。

```bash
lark-cli apps +db-base-execute --app-id <app_id> --sql 'SELECT 1' --dry-run --as user
```

- 返回 `results` 按语句顺序排列；每项 `data` 保持服务端字符串，不转换成 PG 的行数组 / command 结果。只有明确知道该字符串格式时才进一步解析，不能默认它一定是 JSON 行集。
- 多语句失败时，`results` 是失败前已提交的结果前缀，`error_statement_index` 是从 0 开始的失败语句下标；失败语句本身不占一个结果项。保留这些结果，修正失败语句并核实已提交范围后，只继续尚未执行的部分，禁止整批盲重放。
- 某项 `results[].error` 表示该语句已经提交、但结果解码或容量处理失败；也不能据此重跑该语句。网络错误导致结果未知时先核验实际状态，不自动重发整批 SQL。
