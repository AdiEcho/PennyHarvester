# PennyHarvester

> Don't chase 100x. Harvest the last cent.

针对 Polymarket 临近结算、价格在 `0.95–0.99` 之间的二元市场做的本地策略工具。不追高赔率，只做收盘前结果基本明朗的尾盘机会，支持筛选、模拟演练和实盘下单。

后端用 Go（Gin + SQLite），前端用 React（Vite + TypeScript），打包后单进程单端口运行。默认只接 Polymarket，也支持按需开启 BNB Chain 上的 Predict.fun 作为第二个场所。

> **风险提示**：0.99 的盘口一样可能爆冷归零，赚的是 1%–5%，亏起来几乎是全部本金。首次启动默认打开实盘账户，未配置私钥时会拦截所有实盘买单；想先体验直接切到右上角的模拟账户。

## 快速开始

环境要求：Go `1.26.6+`、Node.js `20.19+`（或 `22.12+`）、npm。

### 单端口运行

```bash
make run
```

命令会自动安装前端依赖、构建产物并启动服务，打开 <http://127.0.0.1:8080> 即可。自定义端口或数据库路径：

```bash
ADDR=127.0.0.1:9000 DATABASE_PATH=./data/research.db make run
```

### 开发模式

开两个终端分别启动前后端：

```bash
make dev-backend   # 默认监听 127.0.0.1:8080
make dev-frontend  # 启动 Vite，访问 http://localhost:5173（自动代理 /api）
```

如需连接其他后端地址，设置 `VITE_API_BASE_URL`（默认 `/api/v1`）。

## 主要功能

### 机会雷达与筛选

- 定时拉取 Polymarket Gamma 公开行情（合并临近到期、24h 成交额、流动性三个视图去重），按价格区间、剩余天数、最低流动性和 24h 波动上限过滤候选。
- 默认排除带开赛时间的单场体育赛事，避开加时、点球等临场反转风险；赛季冠军这类长期盘口不受影响。
- 支持中英文市场文案切换（优先读 Gamma 中文翻译，部分未翻译的体育盘口自动组合中文兜底）。
- 每条机会都可以点「获取真实收益」，按 CLOB 实时卖盘和市场真实费率逐档试算成交均价、手续费和净收益率（只读，不下单）。

### 模拟盘与实盘

- 每个账户绑定单一场所，持仓、订单、权益曲线和策略参数各自独立。模拟盘同步实时公开行情，按本地滑点和固定费率记账，可以建多个模拟账户对比不同参数（新建时需填写初始本金）。
- 实盘通过 CLOB 提交 FAK 市价买单，支持 Protocol V1 与 V2（ExchangeV3）市场。所有账户的自动交易默认关闭，开启实盘自动交易需二次确认。
- 实盘下单前会先在本地落库 `pending` 记录；遇超时或结果不明（`unknown`）时，后续扫描会自动查 CLOB 对账并按实际成交明细还原均价，对账完成前暂停该账户的新增自动下单，避免漏单或重复建仓。

### 尾盘窗口与本地止损

- 自动买入只在收盘前的指定窗口内执行（默认非体育 20 分钟、体育 5 分钟、加密 60 秒），同一个盘口买过一次就不会再次自动买入。手动下单不受窗口限制。
- 支持按账户开启本地止损（默认关闭）：Polymarket 没有交易所原生止损单，开启后扫描引擎会定期盯市，参考价跌到加权入场价的设定比例（默认 70%）时提交 FOK 市价单卖出全部剩余份额。
- Polymarket 卖单最低 5 份，因此开启止损时单笔金额不能低于 5 USDC，已有不足 5 份的持仓无法自动止损，只能持有到结算。

### 多场所（Predict.fun）

- 默认只启用 Polymarket，启动时传入 `PREDICTFUN_ENABLED=1` 才会注册 BNB Chain 上的 Predict.fun（支持 `PREDICTFUN_TESTNET=1` 切测试网）。
- Polymarket（USDC/pUSD，6 位小数）与 Predict.fun（USDT，18 位小数）的账本、余额和敞口严格隔离，界面和接口均不做跨币种汇总。
- Predict.fun 支持自动结算和网页发起链上赎回（`redeemPositions`，需要钱包有 BNB 付 gas）；状态未明的链上交易会留在「链上操作」页等人工核对，不会自动换 nonce 重发。

### 运行时配置

数据源地址、网络出口代理（直连 / 跟随环境变量 / 自定义 HTTP 或 SOCKS5，保存前可测连通性）、实盘凭据和可选的网页访问密码都直接在「系统设置」里修改，保存后立刻生效，不用重启服务。

## 配置实盘交易

推荐直接在网页 **系统设置 → 实盘交易凭据** 中填写。私钥、API Key、L2 Secret、Passphrase 和代理密码均以 AES-256-GCM 加密写入 SQLite，密钥文件位于数据库同目录的 `<DATABASE_PATH>.key`（权限 `0600`）。**备份时请把数据库和 `.key` 文件一起备份**，丢了密钥无法解密已存凭据。

### 钱包模式

- **自托管 EOA（`signature_type=0`）**：资金就在私钥地址上，Funder 必须留空。
- **Polymarket 代理钱包（`1` Proxy / `2` Safe / `3` Deposit Wallet）**：在 polymarket.com 注册的账号通常属于这一类。填入控制该钱包的私钥后点「自动检测」，系统会结合 Gamma 公开资料和链上合约核对自动识别类型并填入 Funder。

保存前建议点一次「检测凭据」（只读，不落库、不下单），核对 Signer、Maker、余额和授权额度。

### 邮箱 / Google 登录账号

这类账号默认由 Magic 托管私钥，有两种接入方式：

1. **导出 Magic 私钥**：登录 polymarket.com 后打开官方导出页 <https://reveal.magic.link/polymarket> 导出私钥，在本系统选择「Polymarket 代理钱包」填入并点「自动检测」。
2. **迁移到独立钱包**：在 polymarket.com 把 USDC 提现到自己的 MetaMask / Rabby 等钱包，用新钱包登录一次 polymarket.com 生成代理钱包（或直接用自托管 EOA），再配置新钱包私钥。

### 常见注意点

- **CLOB L2 凭据留空即可**：首次使用时系统会通过私钥自动派生 `apiKey / secret / passphrase`。**不要把 polymarket.com 设置页创建的 Relayer API Key 填进来**，它只用于免 gas 中继，不能用于 CLOB 下单。
- **Protocol V2 市场**：默认开启 `POLYMARKET_PROTOCOL_V2=true` 以支持 V2 市场（ExchangeV3 签单）。首次跑 V2 建议先小额验证，并确认钱包已完成 pUSD 对 ExchangeV3、仓位对 PositionManager 的授权；设为 `false` 可退回只做 V1。
- **结算与领奖**：Polymarket 持仓到期后系统会在本地更新结算盈亏，但**不代为链上赎回**，获胜份额需前往官网手动领取（自托管 EOA 领奖自付 Polygon gas）。Predict.fun 授权后可直接在「我的持仓」发起赎回。
- **Builder Code**：`backend/internal/config/config.go` 中内置了公开的 `BuilderCode` 用于实盘订单归因，不是密钥，也无需配置。

## 默认策略参数

每个账户在「参数设置」保存后都拥有自己的独立参数；未保存前继承全局默认模板，新建账户也以该模板为起点。单场所覆写项（开关、最低流动性、单笔金额、持仓/总敞口、模拟费率）留空即继承账户值。

| 参数 | 默认值 | 说明 |
| --- | ---: | --- |
| 参考价区间 | `0.95 – 0.99` | 仅筛选落在该区间内的二元结果 |
| 最长到期时间 | `30 天` | 仅筛选距结算不超过该天数的市场 |
| 最低流动性 | `10,000` | 过滤盘口深度过浅的市场 |
| 体育市场策略 | `排除单场赛事` | 默认排除可能加时的单场赛事；可选排除全部体育或保留并标风险 |
| 24 小时波动上限 | `0.10` | 参考价 24h 变动超过阈值时跳过，`0` 关闭 |
| 单笔金额 | `100` | 每次买入的名义金额 |
| 单市场 / 单事件 / 总敞口 | `250 / 500 / 1,000` | 单事件敞口限制同一场选举或比赛下所有盘口的合计成本，`0` 不限 |
| 尾盘下单窗口 | `20 分钟 / 5 分钟 / 60 秒` | 分别对应非体育、体育、加密类，`0` 不限；窗口短于扫描间隔可能漏单 |
| 加密最低置信度 | `0.50` | 加密分类自动入场的最低价格门槛，`0` 关闭 |
| 扫描间隔 | `60 秒` | 后台轮询行情与止损检查周期（全局生效） |
| 模拟滑点 / 模拟费率 | `20 bps / 15 bps` | 仅模拟盘生效；实盘动态读市场 `FeeSchedule`（15 bps 近似 `p≈0.97` 时的 Polymarket taker 费） |
| 自动止损 | `关闭`（比例 `0.70`） | 参考价跌至加权入场价的 70% 时触发，不依赖自动交易开关 |

## 环境变量与部署

程序**不会自动加载 `.env` 文件**，需要通过 Shell 或进程管理器注入。常用启动参数如下：

| 变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ADDR` | `127.0.0.1:8080` | HTTP 监听地址 |
| `DATABASE_PATH` | `./data/pennyharvester.db` | SQLite 数据库路径（启动时自动迁移表结构，升级前建议备份） |
| `WEB_DIR` | 空 | 前端构建目录，配置后由后端同端口托管 |
| `PREDICTFUN_ENABLED` | `false` | 设为 `1` 时注册 Predict.fun 场所 |
| `POLYMARKET_PROTOCOL_V2` | `true` | 是否为 V2 市场签 ExchangeV3 订单；`false` 时下单前拒单 |

其余运行时配置（数据源地址、实盘凭据、测试网、出口代理等）优先在网页维护，环境变量只作留空时的兜底，完整列表见 [.env.example](.env.example)。

部署时注意两点：

- 默认仅监听 `127.0.0.1` 且无访问密码，**不要直接暴露到公网**。远程使用请先在「系统设置」开启访问密码并套一层 TLS 反向代理；使用非本地域名访问时需配置 `ALLOWED_HOSTS`，经反代转发真实客户端 IP 时按需配置 `TRUSTED_PROXIES`。
- 本地 SQLite 不支持多实例并发，**切勿在多个实例上同时配置同一个实盘钱包**，否则会导致风控失效或重复下单。

## 开发、测试与对账

```bash
make test        # 后端竞态测试与 vet + 前端类型检查、单测与构建
make test-e2e    # Playwright 前端流程测试（内置 mock API，不连外网）
make test-live   # Predict.fun 公开接口联网冒烟测试（可加 PREDICTFUN_TESTNET=1）
make build       # 构建前后端产物
```

### 只读账本导出

附带的 `ledger-export` 工具以只读方式打开 SQLite，把账户、订单、持仓、链上操作和权益快照导出为 JSON，供与交易所流水核对（不读设置与凭据表，不修改数据库）：

```bash
cd backend
go run ./cmd/ledger-export -db data/pennyharvester.db -account 1 -out ledger.json -pretty
```

字段说明与对账步骤见 [docs/ledger-export.md](docs/ledger-export.md)。

### HTTP API

所有接口挂载在 `/api/v1`，支持 `?account_id=` 指定账户、`?venue=polymarket|predictfun` 按场所筛选。完整路由见 [backend/internal/api/router.go](backend/internal/api/router.go)，多场所接口约定见 [docs/venue-api-contract.md](docs/venue-api-contract.md)。

## 风险与局限

- **高价不等于无风险**：0.95–0.99 尾盘盈亏比极不对称，赢一次赚 1%–5%，遇到黑天鹅反转归零几乎损失全部本金。
- **参考价不等于成交价**：Gamma 返回的是公开参考价，实盘用 FAK 市价单成交，实际收益受买卖点差、深度和实时 taker 费影响；模拟盘只是本地规则估算，不代表实盘表现。
- **本地止损不保价**：止损靠定时轮询和 FOK 市价卖单实现，遇跳空或买盘不足可能卖不出去，或成交价远低于止损线；引擎暂停时止损不执行。
- **使用专用小额热钱包**：本地账本默认钱包专供本策略使用。如果同时在官网手动买卖同一市场，策略可用资金和止损份额都会与链上实际余额出现偏差。
- **合规自负**：请自行确认并遵守所在司法管辖区的法律法规及对应平台的服务条款。

## License

本项目采用 PolyForm Noncommercial 1.0.0 许可协议，详见 [LICENSE](LICENSE)。
