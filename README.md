# Pool Status Board（双号池额度与健康度看板）

轻量级只读公开看板（Go 单二进制 + 内嵌零依赖静态前端），用于统一汇总并脱敏展示 **Antigravity（CLIProxyAPI / CPAMP / lamplighter）** 与 **AIStudio2API（Playground 每日额度）** 双号池的实时可用余量、近期健康度与周期消耗趋势。

## 核心特性

- **零上游推理消耗 & 严格脱敏**：后台定时只读采集并缓存内存快照，所有公开接口均不包含真实邮箱、凭证文件名、`auth_index`、`project_id`、Cookie 或任何密钥。
- **CPAMP 同款近期健康条、6 格效率指标矩阵 & 4 档各模型调用分布**：复用 `auth-files` 接口 20 × 10 分钟分桶数据（近 200 分钟），三色 RGB 线性插值胶囊条 + 整体成功率与时段详情；复用 CPAMP 只读 `monitoring/analytics`（`account_stats` 精确毫秒区间聚合，同 `(from_ms, to_ms)` 自动去重合并查询，含双层活跃启用账号白名单隔离）与 `model-prices`（10 分钟内存缓存）采集 Antigravity 单号、号池加权指标及各模型 **本轮 5h（`model_usage_5h`）/ 近 24h（`model_usage_24h`）/ 本轮 7d（`model_usage_7d`）/ 累计（`model_usage`）** 调用分布（`5h`/`7d` 严格跟随各配额模型桶的当前活跃重置周期起点，休眠/未开窗窗口自动归零，含调用次数、占比、Token、估算价值、缓存命中率与缓存约省），前端提供响应式 **6 格矩阵**、**各模型调用分布通栏卡片**（`本轮 5h | 近 24h | 本轮 7d | 累计` 4 档分段切换、自动落点首个非空档位、空档轻量提示、默认 Top 5 + 原地展开长尾模型、多号单卡折叠明细、手机端防挤压自适应换行与紧凑双行布局）与 `#ui-pop-tip` 悬停/点按详情；单号模式下自动去重省略单号 `history.model_usage*`，`tui` 视图省略 `success_calls / failure_calls`，采用确定性排序与事件触发 + 窗口周期签名 + 5 分钟空闲整点对齐缓存策略保护 `ETag / 304` 稳定性。
- **全站统一触屏点按 + 桌面悬停浮层气泡（`#ui-pop-tip`）**：彻底替代手机端无法触发的原生 HTML `title`，桌面鼠标移入即时跟随预览、手机触屏点按锁定展示（支持一键切换、点击空白/`×`/`Esc`/滚动防抖关闭、视口边界防裁切与 15 秒轮询 DOM 重建无闪退恢复），覆盖 AGY 6 格指标、各模型调用分布明细、总览缓存卡、采样时刻、重置时刻与采样后实时估算明细。
- **周期燃烧分析图（Cycle Burn Chart）**：内存增量缓存近 36 天 `lamplighter` 采样历史，支持 `5 小时 / 7 天` 窗口与多跨度切换、5 级健康色带时间轴、重置断线平滑曲线、匀速参考线、按当前速度延长线预测，以及桌面悬停与移动端全宽触控读数条。
- **Antigravity 多账号可选共享历史与热加载衔接**：支持在 `secrets/history_groups.json`（不入 Git，2 秒无重启热加载，格式参考 `history_groups.example.json`）中将同一家庭组或接力换号的多个 Antigravity 凭证归为 1 个逻辑共享账号；支持 `scope: "all"`（全链路衔接）与 `"cycle"`（仅周期衔接），支持按成员配置 `since` / `until`（RFC3339 或 Unix 秒）精确切片隔离早年独立历史（如 Pro 旧账单与 Argon 窗口），并支持已删凭证离线 `auth_index` 推导、跨号 `.jsonl` 曲线 60s 邻点仲裁、本轮窗口用量/上期参考/满额预测/200m 状态/缓存效率与 4 档模型分布合并，前端身份区展示脱敏衔接徽章与 `#ui-pop-tip` 说明。
- **AIStudio2API 双模式配额核算**：按每日 16:00（北京时间）周期核算全部模型（含 Gemini 文本模型与 Nano Banana 系列画图模型）配额余量与冷却倒计时，并附带本轮分小时消耗趋势柱状图；模型配额矩阵支持分组筛选及 `默认顺序 / 余量升序 / 调用量降序` 切换，移动端卡片完整展示余量与 `已用 X 次`；文本模型采用单账号次数与 Token 双维度短板熔断，画图模型（`tokens: 0`）采用单账号纯按次计额，同时支持模型别名与后缀自动归一化归并。
- **全链路省流传输**：静态资源启动期预哈希与 `gzip` 预压缩（强 `ETag` / `304`）；`/api/snapshot` 支持按需多档视图（`?view=full|summary|compact|tui`）、一次性预序列化/预 `gzip` 与剥离墙钟时间戳的语义 `ETag`（`W/"snap-<view>-<hash>"` + `X-Generated-At-Ms`）条件请求；`/api/antigravity/history` 支持动态 `gzip` 与语义 `ETag`（`W/"hist-<hash>"` + `X-History-To-Sec`）；网页端后台标签页自动暂停轮询、切回前台即时补拉并按采样指纹按需刷新历史图。
- **可选口令门禁**：通过 `.env` 中的 `VIEW_PASSCODE` 保护 `/api/snapshot` 与 `/api/antigravity/history`（常量时间比对）。

## 项目结构

```text
Pool-Status-Board/
├── main.go                    # HTTP 服务、定时刷新、口令校验与 /api/snapshot、/api/antigravity/history 路由
├── config.go                  # 环境变量与本地路径配置加载（含 CPA_HISTORY_GROUPS_FILE）
├── history_groups.go          # Antigravity 多账号共享历史分组热加载、校验与逻辑账号解析
├── types.go                   # 严格脱敏的公开 API DTO 定义
├── cpa_collector.go           # Antigravity 凭证、lamplighter 36 天历史缓存与 CPAMP 统计采集器
├── ais_collector.go           # AIStudio2API 账号、冷却、别名归一化、分时统计与双模式配额采集器
├── sanitize.go                # 匿名代号排序、档位归一化与数值工具函数
├── quotas.json                # AIStudio2API 各档位每日模型配额表（支持文本双维度 / 画图按次计额与热重载）
├── history_groups.example.json # Antigravity 共享历史分组配置脱敏模板（本地请复制到 secrets/history_groups.json）
├── web/index.html             # 零依赖响应式前端入口（搭配 web/app.js 与 web/styles.css）
├── Dockerfile                 # 多阶段静态编译镜像
├── docker-compose.yml         # 容器编排配置
├── .env.example               # 环境变量模板
└── .gitignore                 # 忽略 secrets/ 与 .env 等敏感文件
```

## 快速部署与运维

### 1. 准备本地配置

```bash
cp .env.example .env
chmod 600 .env
# 1) 按实际宿主机路径修改 .env 中的 CPA_* / AIS_ENV_FILE 与外部网络名
# 2) 按需在 .env 中设置 VIEW_PASSCODE（留空则关闭口令保护）

mkdir -p secrets
chmod 700 secrets
# 将 CPAMP Admin Key 写入 secrets/cpamp_admin_key（权限建议 600），支持运行时自动热加载
# 如需 Antigravity 换号/家庭组共享历史，可复制模板到 secrets/history_groups.json（权限建议 600）：
# cp history_groups.example.json secrets/history_groups.json && chmod 600 secrets/history_groups.json
```

### 配套客户端插件

如需直接在 **OpenChamber**（顶栏下拉 / Usage 页 / Work Status / 侧边栏 / 手机端 / 桌面托盘）或 **OpenCode V2 终端 TUI** 中零 Token 实时查看窗口额度，可搭配安装：
- **[openchamber-pool-quota](https://github.com/In-dor/openchamber-pool-quota)**

### 2. 构建与更新

```bash
docker compose up -d --build
```

### 3. 日常配置热更新

- **修改模型配额**：直接编辑 `quotas.json`，采集器通过文件 `mtime + size` 自动热重载，无需重启容器。
- **更新 CPAMP Admin Key**：替换 `secrets/cpamp_admin_key`，后台每 2 秒检测变更并立即触发一次快照刷新。
- **更新 Antigravity 共享历史分组**：创建或编辑 `secrets/history_groups.json`（`CPA_HISTORY_GROUPS_FILE`，默认 `/mnt/secrets/history_groups.json`），后台每 2 秒检测变更并自动热重载刷新（配置异常时保留上一次有效配置并在日志输出脱敏提示）。
- **修改访问口令**：更新 `.env` 中的 `VIEW_PASSCODE` 后执行 `docker compose up -d` 生效。

### 4. 查看健康状态与日志

```bash
docker compose ps
docker compose logs -f --tail 50
curl -s http://127.0.0.1:18380/health
```
