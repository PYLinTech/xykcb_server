# 小雨课程表后端服务 (xykcb-server)

Copyright 2026 重庆沛雨霖科技有限公司 (PYLinTech)  
Contact: PYLinTech@163.com

## 项目简介

`xykcb-server` 是小雨课程表（v5）的官方后端服务，基于 **Go 1.23** 与 **腾讯云 EdgeOne Pages Go Cloud Functions** 构建。系统采用**无状态、零数据库**架构，提供统一规范的 RESTful JSON API（`/api/v1/...`）、多高校教务协议适配、加密会话认证、自动静默续期，以及微信小程序与 WebView 之间的数据桥接控制面。

- **零明文凭据落盘**：用户账号密码经前端公钥加密后随请求头实时传输，仅在内存中解密使用，服务端不保存任何用户账号数据或登录历史日志。
- **单外部依赖核心**：`cloud-functions/go.mod` 仅依赖 Go 标准库与 `golang.org/x/net`，冷启动轻量快速。

## 核心特性

| 特性 | 说明 |
|---|---|
| **无状态加密会话与凭据传输** | `sessionToken`（默认有效期 2 小时）与验证码 `challengeToken`（默认有效期 5 分钟）采用 AES-256-GCM 密封校验；前端登录与业务请求通过 RSA-OAEP-256 加密头 `X-XYKCB-Credential` 传入凭据 |
| **单飞自动重登（Auto-Relogin）** | 受保护路由携带 `X-XYKCB-Credential` 时，若 `sessionToken` 过期或上游教务会话失效：<br>• **免验证码学校**：并发请求通过 `loginSingleFlight` 合并为一次服务端后台重登并重试原请求，同时通过响应头 `X-XYKCB-Session-Token` 与 `X-XYKCB-Session-Expires-At` 下发新会话；<br>• **需验证码学校**：自动向教务拉取新验证码并返回 `428 CAPTCHA_REQUIRED`（`data` 附带图形验证码与 `challengeToken`），引导前端完成验证 |
| **多校协议驱动架构** | 统一 `providers.Provider` 接口抽象，内置 `qznjwhd`（强智移动端 JSON API）与 `qzjsxsd`（强智 PC 端 HTML/JSP）双协议适配器，通过声明式学校配置表管理能力集与作息时间 |
| **缓存与传输优化** | 自动响应 Gzip 压缩（响应体 `≥ 1 KiB`）；`/health`、`/schools`、`/auth/public-key` 支持 ETag / `304 Not Modified`；校历与当前教学周等公共元数据支持进程内 TTL 缓存（传 `?refresh=1` 或请求头 `X-XYKCB-Refresh: 1` 可强制跳过缓存） |
| **小程序文件桥接控制面** | 对接 `XiaoyuRepeater` 中继服务，提供一次性加密房间创建与销毁接口，内置 `Origin` 白名单校验与 IP / 全局滑动窗口限流 |

## 支持学校一览

所有学校当前均开放全部 11 项核心能力：`profile`、`terms`、`schedule`、`grades`、`social_grades`、`exams`、`training_plan`、`teaching_progress`、`academic_warnings`、`textbooks`、`classrooms`。

| 学校 ID | 学校名称 | 协议驱动 | 登录方式 | 验证码 | 默认周数 / 节次 |
|---|---|---|---|---|---|
| `hnit` | 湖南工学院 | `qznjwhd` | 密码登录 | 否（支持后台静默续期） | 20 周 / 10 节次 |
| `hynu` | 衡阳师范学院 | `qzjsxsd` | 密码登录（交错编码） | 否（支持后台静默续期） | 20 周 / 12 节次 |
| `usc` | 南华大学 | `qzjsxsd` | 密码 + 图形验证码 | 是（过期返回 `428 CAPTCHA_REQUIRED`） | 20 周 / 10 节次（周日首列） |

## 项目结构

```text
xykcb_server/
├── edgeone.json                                # EdgeOne Pages 构建与 Go Cloud Functions 配置（超时 120s）
├── public/
│   └── 404.html                                # 非 API HTML 访问回退页
├── .env.example                                # 环境变量示例与密钥生成说明
├── LICENSE / NOTICE                            # Apache 2.0 许可与声明
└── cloud-functions/
    ├── go.mod / go.sum                         # Go 1.23 模块定义（依赖 golang.org/x/net）
    ├── index.go                                # 根路径（/）Cloud Function 入口
    ├── handler_test.go                         # 全链路路由、认证、自动重登与多校集成测试
    ├── health/index.go                         # GET/HEAD /health
    ├── api/v1/                                 # EdgeOne 文件路由入口（每条 v1 接口独立 index.go）
    │   ├── health/index.go
    │   ├── schools/index.go
    │   ├── auth/{public-key,captcha,login}/index.go
    │   ├── me/index.go
    │   ├── terms/index.go
    │   ├── schedule/index.go
    │   ├── grades/index.go
    │   ├── social-grades/index.go
    │   ├── exams/index.go
    │   ├── training-plan/index.go
    │   ├── teaching-progress/index.go
    │   ├── academic-warnings/index.go
    │   ├── textbooks/index.go
    │   ├── classrooms/{meta,idle}/index.go
    │   └── miniapp/bridge/session/index.go
    └── internal/
        ├── api/                                # 路由分发、CORS/Recovery/强制刷新中间件、单飞重登与错误序列化
        ├── auth/                               # AES-256-GCM Token 编解码与 RSA-OAEP-256 凭据加解密
        ├── bridge/                             # XiaoyuRepeater 中继会话控制面客户端
        ├── cache/                              # 进程内通用 TTL 缓存与强制刷新 Context 控制
        ├── config/                             # 学校注册表、能力声明、默认节次时间与学期规则
        ├── httpclient/                         # 带 CookieJar、TLS、超时与响应大小限制的上游 HTTP 客户端
        ├── model/                              # 统一响应信封、错误码、课表与教务数据模型
        ├── parser/                             # 周次/节次解析、课程 SHA-256 ID 与 HTML DOM 工具
        └── providers/
            ├── provider.go                     # 统一 Provider 接口与驱动注册分发
            ├── qznjwhd/                        # 强智移动端 JSON 协议驱动（湖南工学院）
            └── qzjsxsd/                        # 强智 PC 端 JSP/HTML 协议驱动（衡阳师范学院、南华大学）
```

## 环境变量

参考 [.env.example](./.env.example)：

| 变量名 | 必填 | 说明 |
|---|---|---|
| `XYKCB_SESSION_SECRET` | 生产环境必填 | AES-256-GCM 对称密钥源，用于签发与校验 `sessionToken` 和 `challengeToken`（建议 ≥ 32 字节随机串：`openssl rand -hex 32`）。未配置时仅进程内随机生成，跨实例冷启动不可解密。 |
| `XYKCB_CREDENTIAL_PRIVATE_KEY` | 生产环境必填 | RSA-2048+ 私钥（支持 PKCS#8 / PKCS#1 原文、`\n` 转义单行或 Base64 编码 PEM），用于解密前端加密的 `X-XYKCB-Credential` 与登录请求（生成示例：`openssl genpkey -algorithm RSA -pkeyopt rsa_keygen_bits:2048`）。 |
| `XYKCB_REPEATER_URL` / `XYKCB_REPEATER_API_KEY` | 启用小程序桥接时必填 | `XiaoyuRepeater` 中继服务地址与 API Key，用于 `POST/DELETE /api/v1/miniapp/bridge/session`。 |
| `XYKCB_REPEATER_PUBLIC_WS_URL` / `XYKCB_REPEATER_IDLE_TTL_SECONDS` | 可选 | 对外返回的 `wss://` 中继连接地址与房间空闲 TTL（60–3600 秒，默认 300）。 |
| `XYKCB_BRIDGE_ALLOWED_ORIGINS` | 可选 | 逗号分隔的允许创建中继房间的浏览器 `Origin` 白名单（支持 `*`；默认 `https://xykcb.pylin.cn,http://localhost,http://127.0.0.1`，本地开发端口通配）。 |

## API v1 协议规范

### 统一信封与通用头
- **成功响应**：`{"code":"OK","data":...}`
- **失败响应**：`{"code":"<ERR_CODE>","message":"...","data":...}`
- **默认响应头**：所有接口附带 `Cache-Control: no-store`、`X-Content-Type-Options: nosniff` 及 CORS 暴露头 `X-XYKCB-Session-Token, X-XYKCB-Session-Expires-At`。
- **受保护路由通用鉴权**：`/api/v1/me` 至 `/api/v1/classrooms/*` 均强制要求请求头 `Authorization: Bearer <sessionToken>` 与 `X-XYKCB-Credential: xykcb-cred1.<keyId>.<cipher>`。
- **跳过服务端缓存**：可在请求 query 附加 `?refresh=1`（或 `true`），或附带请求头 `X-XYKCB-Refresh: 1`。

### 接口一览

| 方法与路径 | 鉴权方式 | 说明 |
|---|---|---|
| `GET /health`、`GET /api/v1/health` | 无 | 服务健康检查（支持 `HEAD` 与 ETag） |
| `GET /api/v1/schools` | 无 | 获取支持学校列表、登录类型（是否需验证码）与能力集 |
| `GET /api/v1/auth/public-key` | 无 | 获取服务端 RSA-OAEP-256 公钥（SPKI PEM）与 `keyId` |
| `GET /api/v1/auth/captcha?school=<id>` | 无 | 获取图形验证码及绑定的加密 `challengeToken` |
| `POST /api/v1/auth/login` | 无 | 传入加密凭据 `encryptedCredential`（及可选验证码）换取 `sessionToken` 与初始资料；缺失验证码时返回 `428 CAPTCHA_REQUIRED` 并附带新验证码 |
| `GET /api/v1/me` | Bearer + Credential | 获取当前学生基本信息（姓名、学号、学院、专业、班级等） |
| `GET /api/v1/terms` | Bearer + Credential | 获取可选学期列表及当前学期 `currentTermId` |
| `GET /api/v1/schedule?termId=&scope=term\|all` | Bearer + Credential | 获取课程表、`unscheduledCourses` 与学期时间元数据；`scope=term`（默认）拉取单学期，`scope=all` 拉取全部学期 |
| `GET /api/v1/grades?termId=&mode=all\|best` | Bearer + Credential | 获取成绩明细、平均学分绩点与已修总学分/绩点 |
| `GET /api/v1/social-grades?q=` | Bearer + Credential | 获取社会/等级考试成绩（如 CET-4/6） |
| `GET /api/v1/exams?termId=&q=` | Bearer + Credential | 获取考试时间与考场安排 |
| `GET /api/v1/training-plan?source=guidance\|execution&termId=&nature=&attr=&q=` | Bearer + Credential | 获取指导性培养方案或执行计划明细 |
| `GET /api/v1/teaching-progress?termId=` | Bearer + Credential | 获取教学周进度安排 |
| `GET /api/v1/academic-warnings` | Bearer + Credential | 获取学籍/学业预警信息 |
| `GET /api/v1/textbooks?termId=&q=&course=` | Bearer + Credential | 获取学期教材选用与征订确认状态 |
| `GET /api/v1/classrooms/meta?campusId=&termId=` | Bearer + Credential | 获取空闲教室查询所需的校区、教学楼与学期日期范围 |
| `GET /api/v1/classrooms/idle?date=&startNode=&endNode=&campusId=&buildingId=&termId=` | Bearer + Credential | 查询指定日期（`YYYY-MM-DD`）与节次范围（`1..12`）的空闲教室 |
| `POST /api/v1/miniapp/bridge/session` | Origin 白名单 + IP 限流 | 创建微信小程序与 WebView 之间的一次性加密文件桥接房间 |
| `DELETE /api/v1/miniapp/bridge/session` | `closeToken` | 关闭指定桥接房间（支持 query 参数或 JSON body 传入 `roomId` / `closeToken`） |

### 常见业务错误码

| HTTP 状态 | 错误码 | 含义 |
|---|---|---|
| `400` | `BAD_REQUEST` | 请求参数、请求体格式或 `X-XYKCB-Credential` 结构无效 |
| `401` | `UNAUTHORIZED` / `SESSION_EXPIRED` | 缺少鉴权头、会话已过期或上游教务会话失效 |
| `401` | `CREDENTIAL_KEY_EXPIRED` / `INVALID_CREDENTIALS` | 服务端 RSA 公钥已轮换，或教务系统校验账号/密码错误 |
| `401` | `INVALID_CAPTCHA` | 图形验证码错误或已过期 |
| `428` | `CAPTCHA_REQUIRED` | 需要输入图形验证码（`data` 中直接返回新的 `CaptchaChallenge`） |
| `403` / `429` | `FORBIDDEN` / `RATE_LIMITED` | 桥接调用来源不在白名单或请求触发限流 |
| `501` | `UNSUPPORTED_CAPABILITY` | 当前学校未开放该接口能力 |
| `408` / `502` / `504` | `UPSTREAM_TIMEOUT` / `UPSTREAM_ERROR` | 上游教务系统响应超时或返回异常页面 |

## 本地测试与部署

- **环境要求**：Go `1.23+`
- **运行完整单元测试与集成测试**：

```bash
cd cloud-functions
go test -v ./...
```

- **EdgeOne Pages 部署**：仓库根目录已包含 [edgeone.json](./edgeone.json)，静态输出目录为 `public`，`cloud-functions/` 下的各入口文件会自动部署为 Go Cloud Functions（最大执行时长已配置为 `120` 秒）。部署时请在 EdgeOne 控制台注入 `XYKCB_SESSION_SECRET` 与 `XYKCB_CREDENTIAL_PRIVATE_KEY` 环境变量。

## 开源许可

本项目采用 **Apache License 2.0** 开源发布，详情见 [LICENSE](./LICENSE) 与 [NOTICE](./NOTICE)。
