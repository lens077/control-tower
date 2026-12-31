# 配置删除、撤销与回收站

**用户确认**：2026-12-29 17:53 默认保留七天、可恢复、二次确认、可关闭的立即撤销。设计基准：原项目 `.project/design/config-recycle-bin-2026-12-29/index.html`。已合并 PR #4，并于 2027-01-01 00:03（UTC+8）按用户授权迁移生产数据库、上线配置服务及 Web 并启用七天到期清扫。

## 契约与不变式

- `DeleteKey` 在新版服务从硬删除改为可恢复删除，已有请求字段及 `deleted` wire 兼容；旧调用者无预期参数保持原按 key 选中语义，不存在返回 false、不发通知。**新版 UI 唯一删除入口为独立新增 RPC `RecycleKey`**，其 `expected_entry_id/expected_version` 必须严格大于零，且 namespace/env/key 不可缺；旧服务无此路由，返回未实现/404，不调用旧 `DeleteKey`。点击确认前冻结身份和版本，陈旧确认不删除重建/更新的同名 key。不得以任何失败或兼容探测为理由 fallback 到旧 DeleteKey。
- `entry.deleted_at/expires_at/deletion_id/deleted_by` 同步设置，数据库 `clock_timestamp()` 加 168 小时，是到期权威。每次删除生成唯一 UUID；恢复后再次删除使用新 UUID，旧撤销或永久删除请求不能作用于新删除代。普通查询、列表、历史入口、快照均排除回收项。
- `entry_active_key_unique` 部分唯一索引仅约束有效 key。回收项保持 original entry ID、版本、description、secret 标记、revision 全部历史与作者。允许同名 key 重新创建并从 v1 起步；Restore 只针对删除代 + namespace/environment/key、加锁并再查到期，经当前格式/schema 校验后清除回收标记。唯一约束拒绝同名有效配置，不覆盖，即使并发写入。恢复不产生新 revision；其有效状态变化在同事务发 PUT，删除时发 DELETE（保留已有 WatchKeys 事件语义）。旧版 PutKey 仍是 upsert，并非创建专用 RPC；恢复不改变它的原契约。
- `ListDeletedKeys` 只返回元数据，不传内容或历史值；`RestoreDeletedKey` 返回元数据，历史/当前读取仍沿现有权限和脱敏规则。RecycleKey 与三个回收站管理 RPC、DeleteKey 均保持管理员 JWT 专属，service/operator machine token 均不在授权白名单。管理员本来跨 namespace/environment 管理；没有另行构造项目租户语义。所有恢复/清除请求明确绑定 namespace/environment/key，不能错用另一个回收项 UUID。
- 已到期记录从列表立即隐藏，Restore/Purge 的目标查询按 DB 时钟拒绝过期或不存在的删除代；UI 所示剩余时间仅供参考。显式永久删除及物理到期清除只删除已回收的 entry，通过现有 FK cascade 清除历史，不发第二次 DELETE。
- 恢复/删除没有新增独立不可变操作日志；原版本 author、时间及 ID 保持不变。回收记录含操作者、时间，但恢复/永久删除后这些临时回收元数据不再保留。长期审计、每版本独立密钥分类、备份合规保留另属策略。
- 恢复只保留原状态的 secret 标记，未改变旧版本依赖当前 entry 标记的既有机制。需另立敏感历史分类任务，不把本功能当密钥治理修复。
- UI 使用已有主题和资源栏，支持中英、浅深色与窄屏。删除确认前 `ListDeletedKeys` 能力探测仅用于禁用暂不可用的入口；缓存可能来自新版而后续请求落到旧实例，**安全边界在独立 RecycleKey RPC，不在能力探测**。旧服务返回未实现/404 时弹窗保留错误、不显示成功、不走旧 DeleteKey。服务成功返回实际 `recycled` 才显示「已移至回收站」、可撤销；Toast 10s，焦点/悬停暂停，关闭或超时不改变回收记录。恢复及永久删除分别确认，冲突保留旧项。
- 以上 UI 及数据库语义为本分支实现；不等于线上已生效。

## 生产发布 / 回退必须单独授权

1. **新 UI 的 RecycleKey 在旧服务拒绝，不会落入旧 DeleteKey；仍严禁不停机滚动混用新旧 config server 并允许回收操作。** 旧 SQL 读取不了新回收标记；在迁移完成但旧副本还接流量时，旧读取可能看到墓碑，旧 DeleteKey 可能直接硬删。配好备份、记录恢复点；先停用配置写入（必要时短暂停 config 服务），确认没有旧版本进程接流量；再运行迁移并上线全部新 config server，核实 00004、API、服务订阅、回收功能后才放开操作并更新前端。不要从旧镜像与新 schema 混用来证明兼容。
2. 物理清扫 worker 实现为有界批次（最多 100 行/分钟，15 秒超时，`FOR UPDATE SKIP LOCKED` 并重验状态、到期），**默认关闭，只有显式 `CONFIG_RECYCLE_PURGE_ENABLED=true` 才启动**。未启用时到期记录仍不可见、不可恢复，但数据库中并未物理删除；因此正式发布必须在用户确认并验证备份 / 数据安全 / 迁移后明确配置该开关，检查清扫健康和积压，方可满足默认七天永久删除的完整上线要求。没有把此开关写进当前 pre chart，也没有实际清扫生产。
3. 00004 Up 仅新增列、约束、索引，保留旧条目与历史。Down 若任何墓碑存在会主动拒绝，防止误恢复/丢数据；无墓碑可回到旧唯一约束和 schema（先停流量并同时回退应用）。若已使用回收功能，回滚需恢复备份或经用户审批解决回收记录，不自动删除/恢复墓碑。已硬删除数据不能由 Down 找回，备份的保留行为另按备份策略。
4. 生产的数据库约束名、迁移历史、写入口、订阅依赖、备份、部署版本均应在发布前只读审核。未经批准不执行迁移、清扫或部署。

## 验证

在本分支用独立 PostgreSQL 17.12 通过 `scripts/test-recycle-bin-isolated.sh`，外部工具目录由 `PG_BIN` 指定。脚本仅创建随机 loopback 端口、专用账户、临时库并结束清理；无需 Docker、真实配置或生产凭据。

- 数据层：基线 3→4，保留旧密钥/描述/版本；软删后活动列表、命名空间、历史隐藏；事务通知、精确 168h、作用域错误、旧代失效、同名冲突、新建 v1、并发恢复、DB 时钟过期、无可见过期记录、清扫幂等、FK 级联与不可跨 active、永久删除、回退 Down 有墓碑拒绝/无墓碑成功。
- Watch 流：独立测试使用真实 PostgreSQL LISTEN/NOTIFY 和实际 Connect WatchKeys 长流，验证 SNAPSHOT → DELETE（无值）→ GetKey NotFound → 恢复 PUT（同一 v2 与原值）；真实 stream 与合成仓库版本均已纳入隔离脚本。
- 服务层：独立测试服务使用真实 Connect API、实际仓库/DB；浏览器登录为仅测试可用的合成 OIDC，不连接真实 Casdoor。6 组浏览器行为、13 张截图（含新版列表探测成功后切到旧服务的失败关闭反例），0 pageerror、浅深 1440×900 与窄屏 390×844，含取消、软删、撤销、回收恢复、冲突拒绝、永久删除、真实过期隐藏与 secret 脱敏、搜索。跨版本反例在独立旧路由 mux 上收到 404，证明旧硬删除调用 0 次，独立数据库原 entry 身份、值、metadata、时间戳及 revision 全部不变；旧版无 RecycleKey 路由。截图保存 `.scratch/recycle-bin-evidence/`。
- 真实环境 e2e 源码已同步确认与清理步骤，但没有执行；任何操作生产需另授权。不能从本地测试推断真实身份、下游应用热加载与生产迁移均已验收。

## 生产迁移验收（2027-01-01）

- 旧配置服务停止后，仅备份共享数据库的 config schema 及 Goose 版本表，校验 TOC 与摘要；未重导入数据。Goose 3→4，42 条有效配置、202 条历史、52 个机器令牌保留；3 个回收索引和 revision FK 存在。
- 配置服务与 Web 按 PR #5 main commit `0646240` 的镜像固定摘要上线，两个 Deployment 均就绪。生产 `CONFIG_RECYCLE_PURGE_ENABLED=true`，开发环境默认关闭。查询到 0 个已过期回收条目，因此此次没有实际删除记录。
- 公网 healthz 与 Web 200；使用现有 operator token 只读获取网关配置 version 9 成功；未变更网关、未启用全局 Argo CD 或写入真实配置作为测试。
