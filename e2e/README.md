# e2e —— 两个微服务的实机浏览器测试

用真浏览器打**真实环境**，覆盖 config 服务 + Web 控制台与 gateway 两条链路。

## 为什么打真环境

这套用例的价值全在于覆盖只有真环境才会暴露的东西：CSP 响应头、Pangolin 隧道、
Casdoor 单点登录、集群内的 PostgreSQL / Redis / VictoriaMetrics。本地起 mock 一个都测不到。
代价是它依赖外部可用性，因此失败要先看是不是环境抖动，再看是不是代码回归。

## 为什么默认不打生产域

e2e 一天 4 轮，每轮整页加载要拉全量静态资源（含 12 个 woff2 字体与 Monaco 的 `/vs`），
这些请求会被 EdgeOne Makers 的流量统计当成真实用户访问，足以把一个低频站点的看板冲掉。
所以默认目标是 **e2e 专属域** `e2e.control-tower.apikv.com`：它与生产域
`control-tower.apikv.com` 指向**同一份 Makers 部署**（同一份 dist、同一套 Casdoor 与后端
API），只是 Host 不同，于是流量在 EdgeOne 指标里能按域名精确分开 —— 域名不在抽样维度里，
是精确统计而不是抽样估算。

要验证生产域自身的链路（DNS / 证书 / 生产回调）就显式传：

```bash
E2E_CONFIG_URL=https://control-tower.apikv.com pnpm test
```

此外所有请求都带 UA 标记 `control-tower-e2e/1.0`（`playwright.config.ts` 的
`E2E_UA_MARKER`）：万一因域名没绑、白名单没加等原因临时回退到生产域，这部分流量仍能在
EdgeOne「数据分析 → 指标分析」里按 User-Agent 筛掉。改这个常量要同步改
`.github/workflows/e2e.yml` 里 preflight curl 的 `-A` 参数。

为什么不是按 IP 过滤：GitHub Actions 托管 runner 的出口 IP 有 **7081 个 CIDR**
（`curl https://api.github.com/meta` 的 `actions` 字段），根本没法维护。

## 跑起来

```bash
cd e2e
pnpm install
pnpm run install-browser          # 首次:装 chromium
E2E_USERNAME=<账号> E2E_PASSWORD=<口令> pnpm test
```

凭据只从环境变量来，不写进仓库（AGENTS.md 硬约束 4）。缺变量时 `global-setup` 直接报错退出。

可覆盖的地址变量：

| 变量 | 默认值 |
|---|---|
| `E2E_CONFIG_URL` | `https://e2e.control-tower.apikv.com`（e2e 专属域，见下节） |
| `E2E_CONFIG_API_URL` | `https://config-api.apikv.com` |
| `E2E_GATEWAY_URL` | `https://gateway.apikv.com` |
| `E2E_METRICS_URL` | `https://metrics.apikv.com` |
| `E2E_METRICS_TOKEN` | 无默认，必填。metrics.apikv.com 经 vmauth 只读，取值 `kubectl -n victoriametrics get secret vmauth-credentials -o jsonpath='{.data.read-token}' \| base64 -d`；CI 用仓库 Secret 同名变量 |
| `E2E_ADMIN_MUTATIONS` | `false`；设为 `true` 时运行 Machine Token 签发/吊销测试 |

管理面变更测试需要显式打开：

```bash
E2E_USERNAME=<账号> E2E_PASSWORD=<口令> E2E_ADMIN_MUTATIONS=true \
  pnpm exec playwright test tests/config-watch-admin.spec.ts
```

失败后看报告：`pnpm run report`（失败用例带 trace 与录像）。

## 在 CI 里怎么跑

工作流 [`.github/workflows/e2e.yml`](../.github/workflows/e2e.yml)。正常有两个触发口：

| 触发 | 用法 |
|---|---|
| `workflow_dispatch` | **主用法：每次 `kubectl apply` 之后手动跑一次**。可传 `config_url` / `config_api_url` / `gateway_url` / `metrics_url` 打别的环境；传 `admin_mutations=true` 时再运行管理面变更测试 |
| `schedule`（每 6 小时） | 巡检「没人动代码但环境自己坏了」——证书过期、隧道域名改名、上游依赖挂掉；不签发 Machine Token |

2026-08-31 三条公网 HTTPRoute 已恢复，workflow 中的 6 小时 `schedule` 也已恢复，合入
`main` 后生效。切换到 pre gateway 后，已用 `workflow_dispatch` 手动跑通一次真实环境验收。

⚠️ 2026-10-25：`schedule` **暂时注释掉了**。原因是 e2e 默认目标切到了 e2e 专属域
`e2e.control-tower.apikv.com`，而该域名要在 EdgeOne Makers 控制台绑定到项目
`control-tower-web`、签发证书，并把 `https://e2e.control-tower.apikv.com/callback` 加进
Casdoor 应用 `ecommerce` 的回调白名单。这三步完成前巡检必然红，且红的原因与代码无关。
手动 dispatch 验证通过后取消 `.github/workflows/e2e.yml` 里 schedule 的注释即可恢复。

```bash
# 常规发布后验收。
gh workflow run e2e.yml --repo lens077/control-tower --ref main

# 涉及 WatchKeys / connections / Machine Token 时，显式打开管理面变更测试。
gh workflow run e2e.yml --repo lens077/control-tower --ref main -f admin_mutations=true

gh run list --workflow=e2e.yml --limit 1 --repo lens077/control-tower
```

`RevokeMachineToken` 按设计保留禁用行作为审计记录，不能像临时配置 key 一样物理删除。因此
`admin_mutations` 默认关闭，避免 6 小时巡检持续累积审计行；发布或鉴权变更后手动打开一次即可。
测试会在结束时删除临时 key，并确保新签发的 token 已吊销。

**没挂在 PR 上**，这是有意的：用例断言的是「已经部署出去的东西是否正常」，而 PR 里的代码
还没构建成镜像、更没上集群。挂 PR 只会得到两种坏结果——测的是旧版本（绿了但无意义），
或被外部环境抖动把无辜 PR 拦红。

凭据存仓库 Secrets `E2E_USERNAME` / `E2E_PASSWORD`。失败时报告与 trace 作为
artifact 上传，保留 7 天。

### 失败通知

失败会发到 ntfy，与 Gatus / Healthchecks / Alertmanager 共用同一个私有 topic 与 bearer token
（Secrets：`NTFY_URL` / `NTFY_TOPIC` / `NTFY_TOKEN`）。

通知正文**带上具体挂了哪几条用例**——只发「e2e 失败了」没有信息量，收的人还得点进来
才知道发生了什么。实现上额外出一份 JSON reporter，用 jq 递归抽失败用例名；解析不到时
显式说明「多半是依赖安装、装浏览器或登录阶段就失败了」，避免「0 条失败用例」被当成误报。

恢复通知 B1 也已落地：成功运行时用 GitHub Actions API 查询上一次已完成运行；只有
`failure → success` 才发一条「✅ 已恢复」，连续 success 不重复发（2026-08-31 两条路径均实测）。
不使用 actions/cache 记状态：cache key 不可变，跨 run 更新同一状态需要滚动 key，反而更脆。

⚠️ 想演练失败路径就带一个打不通的地址触发，例如
`gh workflow run e2e.yml -f gateway_url=http://127.0.0.1:1`。**这会真实发出一条 ntfy**。

## 登录态怎么处理

`global-setup.ts` 登录一次，存下的是 **Casdoor 那边的会话 Cookie**，不是控制台的登录态——
控制台把 access token 只放在内存里，整页加载后靠隐藏 iframe 向 Casdoor 做 `prompt=none`
静默续期换回来。所以「存 Casdoor Cookie + 每条用例整页打开」这套组合，顺带把静默续期
这条链路也持续回归了。

### 登录诊断与离线验证（2026-12-30）

历史手动巡检 51747860761、51750054655、52340947852 均已进入 Casdoor 用户名/密码登录页面，但未返回控制台，最终 `waitForURL` 超时。三次均为显式生产域巡检，不是本轮回收站 PR 的 CI。旧日志没有记录提交阶段的网络结果或短暂业务提示，因此不能从 HTTP/页面截图判断是凭据、表单、网络还是回调问题；本次**不宣称已修复真实身份服务**。

`global-setup` 保留严格的登录通过标准：精确目标 origin，且必须实际出现「登出」按钮；任何未通过继续抛错。登录提交期间的同源 POST 数量、认证路径分类数、HTTP 状态和网络失败计数、瞬态可见提示分类写入诊断。HTTP 200 不等于登录成功。报告不记录 OAuth query、hash、未知路径、请求/响应体、表单值或账号。出错时仍需根据分类查看实际服务日志，凭据与 Casdoor 策略变更需独立授权。

`pnpm test:login-diagnostics` 只运行 loopback 合成页面的 Playwright 验证，不加载真实环境 globalSetup、不读取 Secrets、不访问生产、不签发真实会话。运维 e2e workflow 在安装 Chromium 后先执行这一组，再运行原有真实环境测试；真实环境测试失败仍为失败，不跳过。

## 用例与它们守住的故障

每条用例都对应一个真实发生过的故障，注释里写明是哪一个。

| 用例 | 守住的故障 |
|---|---|
| 整页加载后保持登录 | CSP 少了 `frame-src`，静默续期的 iframe 被拦 → 每次刷新退回「请先登录」，深链永远打不开 |
| 深链打开 `/edit` 渲染编辑器 | Monaco 从 `cdn.jsdelivr.net` 取 loader 被 `script-src 'self'` 拦掉 → 永远停在 `Loading...` |
| 历史页 diff 编辑器 | 同上，`DiffEditor` 是另一条入口 |
| 系统页指标有数据 | 指标链路三连：域名改名后 collector 还推旧域名、VM 没开 `usePrometheusNaming`、主机指标缺 DaemonSet |
| 无未翻译的原始 key | 代码引用了不存在的 `common:` 命名空间，按钮上直接显示 `action.save` |
| 无 CSP 违规与未捕获异常 | 兜底：新加的跨源资源忘了在 CSP 里放行 |
| **写路径：新建→保存→再存→回滚→删除** | 读路径全绿只说明「画得出来」；写链路要穿过版本号、schema 校验（`enforce`）、回滚语义（把旧内容写成新版本而非删历史） |
| `WatchKeys` 收到 SNAPSHOT 与 PUT | 只测 unary 读写发现不了长流被代理或 `WriteTimeout` 截断，也发现不了 PG 通知链路失效 |
| `/connections` 显示真实 watching client | 页面能导航不代表 presence 记录、client identity 与目标 key 能正确汇总和展示 |
| 吊销 token 后断流并拒绝读取 | 只测按钮存在不代表吊销落库、心跳复验和后续 401 真正生效 |
| gateway `/healthz` `/readyz` | 网关没部署，或 HTTPRoute 的 backendRef 指向不存在的 Service |
| 受保护路由 fail-close | 鉴权被绕过（2xx）或网关自身出错（5xx） |
| `/config.v1.*` 不经网关暴露 | 路由边界被破坏 |

## 已知的判断陷阱

- **只断言「编辑器容器存在」不够**：加载失败时兜底占位符在同一个位置，必须断言真实内容行
  （`.view-line`）。
- **只探 `/healthz` 不够**：网关起来了但路由表/公钥没加载成也会返回 200，要看 `/readyz`。
- **写路径的数据隔离**：写在专用命名空间 `e2e`，key 带时间戳。namespace 输入框是 freeSolo 的，
  而删掉最后一个 key 时 namespace 会随之消失——所以跑完不留痕迹，也不碰真实业务命名空间。
- **往 Monaco 里写内容不能用 `page.keyboard`**：按键会落到文档上而不是编辑器里，全选不生效，
  新内容被**追加**在旧内容后（实测拿到 `e2e: v1e2e: v2`）；改点它自己的 `textarea.inputarea`
  又是隐藏元素、可操作性检查过不去。现在走 `model.setValue`，应用侧 onChange 路径不变。
- **浏览页的命名空间来自 valtio store，不是 URL**：拼 `/?ns=…&env=…` 打开，页面显示的仍是
  默认命名空间，断言会以「key 不在列表里」的形式失败，指向错误的方向。
- **等编辑器把已有内容加载出来再动它**：`/edit` 是先渲染空编辑器、拿到响应后回填的，
  抢在回填前输入会被覆盖，最后表现成「保存了但版本号没动」。
- **图表空 ≠ 后端不可用**：后端不可用时前端会显式提示；查询成功但零序列则是指标名或标签对不上，
  两者要分开断言。
- **累计计数器的「窗口内零命中」不能用 `max_over_time`**：它取的是窗口内最大累计值，回答的是
  「这个实例历史上有没有命中过」。Pod 重启后旧实例会变成一条带着历史总数的 stale 时序，只要
  最后一个样本没滑出窗口，断言就一直红，和窗口内的真实行为无关（2026-09-20 实测：pre 旧实例
  `0db7e519` 带着 12 停在 `2026-09-15T10:00Z`，此后所有实例当前值都是 0）。用 `increase`，
  它处理计数器重置、只看窗口内增量。
- **UI 改版会悄悄多出同名按钮**：`0.2.16` 给 header 加了第二个「登录」，`global-setup` 里未限定
  作用域的 `getByRole` 立刻撞 Playwright 严格模式（`resolved to 2 elements`），登录阶段就挂，
  16 条用例一条都跑不到。断言跨越整页的控件时限定 `getByRole("main")` / `getByRole("banner")`。
