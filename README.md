# 小雨课程表后端服务 (xykcb_server)

Copyright 2026 重庆沛雨霖科技有限公司 (PYLinTech)  
Contact: PYLinTech@163.com

## 项目简介

`xykcb_server` 是小雨课程表（v5）的官方后端服务，基于 **Go 1.24** 与 **腾讯云 EdgeOne Pages Go Cloud Functions（chi Framework 模式）** 构建。服务采用无状态、零数据库架构，提供统一的 RESTful JSON API（`/api/v1/...`）、多高校教务系统适配、加密会话与凭据传输、会话自动续期，以及微信小程序与 WebView 之间的中继桥接控制面。

## 主要特性

- **无状态认证与凭据加密**：`sessionToken`（默认有效期 2 小时）与验证码 `challengeToken`（默认有效期 5 分钟）采用 AES-256-GCM 加密签发与校验；登录及受保护接口通过 RSA-OAEP-256 加密头 `X-XYKCB-Credential` 传入凭据，明文仅在内存中使用，不落盘、不存库。
- **会话自动续期**：受保护路由携带 `X-XYKCB-Credential` 时，若会话或上游教务登录失效：
  - **免验证码学校**：自动合并并发重登并重试原请求，同时通过响应头 `X-XYKCB-Session-Token` 与 `X-XYKCB-Session-Expires-At` 返回新会话；
  - **需验证码学校**：自动拉取新验证码并返回 `428 CAPTCHA_REQUIRED`（`data` 附带验证码图片与 `challengeToken`）。
- **多高校协议适配**：基于统一 `providers.Provider` 接口抽象，内置 `qznjwhd`（强智移动端 JSON API）与 `qzjsxsd`（强智 PC 端 HTML/JSP）双协议驱动。
- **缓存与传输优化**：响应体 `≥ 1 KiB` 自动启用 Gzip 压缩；`/health`、`/schools`、`/auth/public-key` 支持 ETag / `304 Not Modified`；校历与教学周等公共数据支持进程内 TTL 缓存（支持 `?refresh=1` 或请求头 `X-XYKCB-Refresh: 1` 强制刷新）。
- **小程序文件桥接**：对接 `XiaoyuRepeater` 提供一次性加密中继房间的创建与销毁接口，支持 `Origin` 白名单校验，上游限流时自动在 30 秒内每秒重试。

## 支持学校

以下学校均开放全部 11 项能力：`profile`、`terms`、`schedule`、`grades`、`social_grades`、`exams`、`training_plan`、`teaching_progress`、`academic_warnings`、`textbooks`、`classrooms`。

| 学校 ID | 学校名称 | 协议驱动 | 登录方式 | 验证码 | 默认周数 / 节次 |
|---|---|---|---|---|---|
| `hnit` | 湖南工学院 | `qznjwhd` | 密码登录 | 否（支持后台自动续期） | 20 周 / 10 节次 |
| `hynu` | 衡阳师范学院 | `qzjsxsd` | 密码登录 | 否（支持后台自动续期） | 20 周 / 12 节次 |
| `usc` | 南华大学 | `qzjsxsd` | 密码 + 图形验证码 | 是（过期返回 `428 CAPTCHA_REQUIRED`） | 20 周 / 10 节次（周日首列） |

## 项目结构

```text
xykcb_server/
├── edgeone.json                                # EdgeOne Pages 构建与 Cloud Functions 配置（maxDuration: 120）
├── public/
│   └── 404.html                                # 非 API HTML 访问回退页
├── .env.example                                # 环境变量模板
├── LICENSE / NOTICE                            # Apache 2.0 许可与声明
└── cloud-functions/
    ├── go.mod / go.sum                         # Go 1.24 模块定义（chi/v5 + x/net）
    ├── index.go                                # EdgeOne Go Framework (chi) 统一入口
    ├── handler_test.go                         # 路由、认证、自动续期与多校集成测试
    └── internal/
        ├── api/                                # 路由分发、CORS、缓存与自动重登中间件
        ├── auth/                               # AES-256-GCM 令牌编解码与 RSA-OAEP-256 凭据加解密
        ├── bridge/                             # XiaoyuRepeater 中继会话客户端
        ├── cache/                              # 进程内 TTL 缓存与强制刷新控制
        ├── config/                             # 学校配置、能力声明与默认作息时间
        ├── httpclient/                         # 带 CookieJar、TLS 与超时限制的 HTTP 客户端
        ├── model/                              # 统一响应信封、错误码与数据结构
        ├── parser/                             # 课表解析与 HTML DOM 工具
        └── providers/
            ├── provider.go                     # 统一 Provider 接口与驱动注册
            ├── qznjwhd/                        # 强智移动端协议驱动（湖南工学院）
            └── qzjsxsd/                        # 强智 PC 端协议驱动（衡阳师范学院、南华大学）
```

## 环境变量

参考 [.env.example](./.env.example)。

| 变量名 | 是否必填 | 说明 |
|---|---|---|
| `XYKCB_SESSION_SECRET` | **启动必填** | AES-256-GCM 会话与验证码密钥源（建议 ≥ 32 字节随机串），同时用于签发桥接 `closeToken`。未配置将直接拒绝启动。 |
| `XYKCB_CREDENTIAL_PRIVATE_KEY`（或 `_1`..`_8`） | **启动必填** | RSA-2048+ 私钥，支持 PKCS#8 / PKCS#1 PEM 原文、`\n` 转义单行、Base64 PEM 或 Base64 DER。在 EdgeOne Pages 等单变量 1000 字符限制平台上，请改用连续分片 `XYKCB_CREDENTIAL_PRIVATE_KEY_1` + `_2`（最多 `_8`，不可与单变量同时设置或跳号）。未配置或格式无效将直接拒绝启动。 |
| `XYKCB_REPEATER_URL` | **桥接必填** | `XiaoyuRepeater` 服务 HTTP(S) 地址（如 `https://repeater.example.com`），末尾 `/` 会自动去除。 |
| `XYKCB_REPEATER_API_KEY` | **桥接必填** | `XiaoyuRepeater` Bearer API Key。 |
| `XYKCB_REPEATER_PUBLIC_WS_URL` | **桥接必填** | 下发给客户端的公开 `ws://` / `wss://` 中继地址（如 `wss://repeater.example.com`），末尾 `/` 会自动去除。 |
| `XYKCB_BRIDGE_ALLOWED_ORIGINS` | **桥接必填** | 逗号分隔的允许创建中继房间的 `Origin` 白名单（如 `https://xykcb.example.com,http://localhost,http://127.0.0.1`），支持 `*`，`localhost` / `127.0.0.1` 自动通配端口。桥接 4 个必填项任一缺失或无效时返回 `503 BRIDGE_NOT_CONFIGURED`。 |
| `XYKCB_REPEATER_IDLE_TTL_SECONDS` | 可选 | 中继房间空闲过期秒数（范围 `60`–`3600`，默认 `300`）。 |

### 密钥生成示例

```bash
# 1) 生成 XYKCB_SESSION_SECRET
openssl rand -hex 32

# 2) EdgeOne Pages 分片私钥（DER Base64 拆为两段，每段不超过 800 字符）
K=$(openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 -outform DER 2>/dev/null | base64 | tr -d '\n')
P1=$(printf '%s' "$K" | cut -c1-800)
P2=$(printf '%s' "$K" | cut -c801-)
printf '=== XYKCB_CREDENTIAL_PRIVATE_KEY_1 (%d) ===\n%s\n\n=== XYKCB_CREDENTIAL_PRIVATE_KEY_2 (%d) ===\n%s\n' "${#P1}" "$P1" "${#P2}" "$P2"

# 3) 普通服务器单变量私钥（单行 Base64 PEM）
openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048 2>/dev/null | base64 | tr -d '\n'; echo
```

## API 说明

### 响应格式与通用头

- **成功响应**：`{"code":"OK","data":...}`
- **失败响应**：`{"code":"<ERR_CODE>","message":"...","data":...}`
- **通用响应头**：`Cache-Control: no-store`、`X-Content-Type-Options: nosniff`、`Access-Control-Expose-Headers: X-XYKCB-Session-Token, X-XYKCB-Session-Expires-At`
- **受保护接口鉴权**：`/api/v1/me` 至 `/api/v1/classrooms/*` 均要求请求头 `Authorization: Bearer <sessionToken>` 与 `X-XYKCB-Credential: xykcb-cred1.<keyId>.<cipher>`
- **跳过缓存**：请求 query 传 `?refresh=1`（或 `true`），或附带请求头 `X-XYKCB-Refresh: 1`

### 接口列表

| 方法与路径 | 鉴权方式 | 说明 |
|---|---|---|
| `GET /health`、`GET /api/v1/health` | 无 | 服务健康检查（支持 `HEAD` 与 ETag） |
| `GET /api/v1/schools` | 无 | 获取支持学校列表、登录类型与能力集 |
| `GET /api/v1/auth/public-key` | 无 | 获取服务端 RSA-OAEP-256 公钥与 `keyId` |
| `GET /api/v1/auth/captcha?school=<id>` | 无 | 获取图形验证码及 `challengeToken` |
| `POST /api/v1/auth/login` | 无 | 传入加密凭据 `encryptedCredential`（及可选验证码）登录；需验证码时返回 `428 CAPTCHA_REQUIRED` |
| `GET /api/v1/me` | Bearer + Credential | 获取学生基本信息 |
| `GET /api/v1/terms` | Bearer + Credential | 获取学期列表与当前学期 `currentTermId` |
| `GET /api/v1/schedule?termId=&scope=term\|all` | Bearer + Credential | 获取课程表、`unscheduledCourses` 与学期时间元数据 |
| `GET /api/v1/grades?termId=&mode=all\|best` | Bearer + Credential | 获取成绩明细与学分绩点统计 |
| `GET /api/v1/social-grades?q=` | Bearer + Credential | 获取社会/等级考试成绩 |
| `GET /api/v1/exams?termId=&q=` | Bearer + Credential | 获取考试时间与考场安排 |
| `GET /api/v1/training-plan?source=guidance\|execution&termId=&nature=&attr=&q=` | Bearer + Credential | 获取培养方案或执行计划明细 |
| `GET /api/v1/teaching-progress?termId=` | Bearer + Credential | 获取教学周进度安排 |
| `GET /api/v1/academic-warnings` | Bearer + Credential | 获取学籍/学业预警信息 |
| `GET /api/v1/textbooks?termId=&q=&course=` | Bearer + Credential | 获取学期教材信息 |
| `GET /api/v1/classrooms/meta?campusId=&termId=` | Bearer + Credential | 获取空闲教室查询校区与教学楼元数据 |
| `GET /api/v1/classrooms/idle?date=&startNode=&endNode=&campusId=&buildingId=&termId=` | Bearer + Credential | 查询指定日期与节次的空闲教室 |
| `POST /api/v1/miniapp/bridge/session` | Origin 白名单 | 创建微信小程序桥接中继房间 |
| `DELETE /api/v1/miniapp/bridge/session` | `closeToken` | 关闭指定桥接房间（支持 query 或 JSON body） |

### 常见错误码

| HTTP 状态 | 错误码 | 说明 |
|---|---|---|
| `400` | `BAD_REQUEST` | 请求参数、请求体或凭据格式无效 |
| `401` | `UNAUTHORIZED` / `SESSION_EXPIRED` | 缺少鉴权头、会话已过期或上游登录失效 |
| `401` | `CREDENTIAL_KEY_EXPIRED` / `INVALID_CREDENTIALS` | 服务端 RSA 公钥已变更，或教务账号密码错误 |
| `401` | `INVALID_CAPTCHA` | 图形验证码错误或已过期 |
| `428` | `CAPTCHA_REQUIRED` | 需要输入图形验证码（`data` 返回新验证码） |
| `403` | `FORBIDDEN` / `INVALID_CLOSE_TOKEN` | `Origin` 不在允许列表中，或 `closeToken` 无效 |
| `429` | `RATE_LIMITED` | 上游教务系统或 `XiaoyuRepeater` 触发限流（30 秒内每秒重试后仍失败） |
| `501` | `UNSUPPORTED_CAPABILITY` | 当前学校未开放该能力 |
| `503` | `BRIDGE_NOT_CONFIGURED` | 小程序桥接环境变量未完整配置 |
| `408` / `502` / `504` | `UPSTREAM_TIMEOUT` / `UPSTREAM_ERROR` / `BRIDGE_UPSTREAM_ERROR` | 上游教务系统或 `XiaoyuRepeater` 请求超时或异常 |

## 本地测试与部署

- **环境要求**：Go `1.24+`
- **运行测试与交叉编译检查**：

```bash
cd cloud-functions
go test -v ./...
GOOS=linux GOARCH=amd64 go build ./...
```

- **EdgeOne Pages 部署**：基于根目录 [edgeone.json](./edgeone.json)（静态目录 `public`，函数最大超时 `120` 秒）与 `cloud-functions/index.go`（chi Framework 模式）构建部署。
  1. 在 EdgeOne Pages 控制台配置好 `XYKCB_SESSION_SECRET`、`XYKCB_CREDENTIAL_PRIVATE_KEY_1` + `XYKCB_CREDENTIAL_PRIVATE_KEY_2` 以及桥接所需的 4 个环境变量；
  2. 推送代码触发自动构建与部署；
  3. 部署完成后请求 `/health` 与 `/api/v1/auth/public-key` 核验服务状态与公钥 `keyId`。

## 开源许可

本项目采用 **Apache License 2.0** 开源发布，详情见 [LICENSE](./LICENSE) 与 [NOTICE](./NOTICE)。
