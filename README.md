# xykcb-server

小雨课程表后端服务，基于**腾讯云 EdgeOne Pages Go Cloud Functions**（`cloud-functions/` Handler 模式）全新重写，提供标准 RESTful JSON API（`/api/v1/...`）与无状态加密会话认证。

## 架构与目录结构

```text
xykcb_server/
├── edgeone.json                        # EdgeOne Go Cloud Functions 配置
├── public/
│   └── 404.html                        # 静态 404 页面
├── .env.example                        # 环境变量说明（XYKCB_SESSION_SECRET）
└── cloud-functions/
    ├── go.mod
    ├── go.sum
    ├── index.go                        # EdgeOne Go Handler 根入口（/）
    ├── handler_test.go                 # 全链路路由、认证与多校适配集成测试
    ├── health/index.go                 # GET /health
    ├── api/v1/                         # 文件路由入口（每条 v1 接口对应独立 index.go）
    │   ├── health/index.go
    │   ├── schools/index.go
    │   ├── auth/captcha/index.go
    │   ├── auth/login/index.go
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
    │   └── classrooms/
    │       ├── meta/index.go
    │       └── idle/index.go
    └── internal/
        ├── api/                        # v1 路由、CORS/Recovery 中间件、统一错误响应
        ├── auth/                       # AES-256-GCM 无状态 Session Token 与验证码 Challenge Token
        ├── config/                     # 学校注册表、能力声明与默认作息时间配置
        ├── httpclient/                 # 标准 TLS + CookieJar + 超时与响应大小保护的上游客户端
        ├── model/                      # 规范化 JSON 请求/响应结构体与域错误定义
        ├── parser/                     # 周次/节次解析、SHA-256 课程 ID 与 golang.org/x/net/html DOM 工具
        └── providers/
            ├── provider.go             # 统一 SchoolProvider 接口与驱动分发器
            ├── qznjwhd/                # 强智移动端 JSON API 协议驱动（湖南工学院）
            └── qzjsxsd/                # 强智 PC 端 JSP/HTML 协议驱动（衡阳师范学院、南华大学）
```

## 环境变量

| 变量名 | 必填 | 说明 |
|---|---|---|
| `XYKCB_SESSION_SECRET` | 生产环境必填 | 用于 AES-256-GCM 加密/校验无状态 `sessionToken` 与 `challengeToken`。未设置时仅在单进程内生成临时随机密钥，无法跨多实例冷启动解密。 |

## API v1 协议规范

所有接口返回统一 JSON 信封：`{"code":"OK","data":...}` 或 `{"code":"<ERR_CODE>","message":"...","data":...}`，并附带 `Cache-Control: no-store` 与 CORS 响应头。

| 方法与路径 | 鉴权 | 说明 |
|---|---|---|
| `GET /health`（或 `/api/v1/health`） | 无 | 服务健康检查 |
| `GET /api/v1/schools` | 无 | 获取支持学校列表、登录方式（是否需验证码）与能力 `capabilities` |
| `GET /api/v1/auth/captcha?school=<id>` | 无 | 获取图形验证码及绑定的 `challengeToken`（用于需验证码学校） |
| `POST /api/v1/auth/login` | 无 | 登录换取加密 `sessionToken`（Token 不包含用户明文密码）；缺验证码时返回 `428 CAPTCHA_REQUIRED` 并附带新验证码 |
| `GET /api/v1/me` | Bearer Token | 获取学生基本信息（支持 `profile` 能力的学校） |
| `GET /api/v1/terms` | Bearer Token | 获取可选学期列表及当前学期 `currentTermId` |
| `GET /api/v1/schedule?termId=&scope=term\|all` | Bearer Token | 获取课表、`unscheduledCourses` 与学期元数据；默认仅拉取当前或指定学期（`scope=term`），可选全量拉取 |
| `GET /api/v1/grades?termId=&mode=all\|best` | Bearer Token | 获取成绩单、平均学分绩点与已修总学分/总绩点（支持 `grades` 能力的学校） |
| `GET /api/v1/social-grades?q=` | Bearer Token | 获取社会/等级考试成绩，如 CET-4/6（支持 `social_grades` 能力的学校） |
| `GET /api/v1/exams?termId=&q=` | Bearer Token | 获取考试安排（支持 `exams` 能力的学校） |
| `GET /api/v1/training-plan?source=guidance\|execution&nature=&attr=&q=` | Bearer Token | 获取培养方案明细（`guidance`）或执行计划（`execution`） |
| `GET /api/v1/teaching-progress?termId=` | Bearer Token | 获取教学周进度安排（支持 `teaching_progress` 能力的学校） |
| `GET /api/v1/academic-warnings` | Bearer Token | 获取学籍/学业预警记录（支持 `academic_warnings` 能力的学校） |
| `GET /api/v1/textbooks?termId=&q=&course=` | Bearer Token | 获取学期教材列表（支持 `textbooks` 能力的学校） |
| `GET /api/v1/classrooms/meta?campusId=&termId=` | Bearer Token | 获取空闲教室查询所需校区、教学楼、教室类型与日期范围（默认当前学期） |
| `GET /api/v1/classrooms/idle?date=&startNode=&endNode=&campusId=&buildingId=&roomType=` | Bearer Token | 查询指定日期与节次的空闲教室 |

### 支持学校与前端协议对照

| 学校 ID | 学校 | 协议驱动 | 前端抓包核实情况 |
|---|---|---|---|
| `hnit` | 湖南工学院 | `qznjwhd` | 依据 `https://jw.hnit.edu.cn/dist/#/` 公开 SPA 代码完整核实：`serverconfig.json`（`/njwhd`）、`POST /login`（AES-128-ECB + 双重 Base64）、`token` 请求头、`/getXnxqList`、`/currentTerm`、`/Get_sjkbms`、`/student/curriculum`（含 `jcdatalist`）、`/semesterList`、`/student/termGPA`、`/student/examinationArrangement`、`/student/guidanceTeaching`、`/student/my`。 |
| `hynu` | 衡阳师范学院 | `qzjsxsd` | 已完成真实账号全模块联调验收：`POST /Logon.do?method=logon&flag=sess` + `scode#sxh` 交错编码提交 `POST /Logon.do?method=logon`；`/jsxsd/grxx/xsxx`（个人资料）、`/jsxsd/framework/main_index_loadkb.jsp`（当前周次）、`/jsxsd/xskb/xskb_list.do`（1-12 节次、跨行课程名拼接与 `备注:`/`dataTables` 未排课课程）+ `/jsxsd/jxzl/jxzl_query`（校历与入学年份限定 `scope=all`）、`/jsxsd/kscj/cjcx_query` + `cjcx_list`（成绩与绩点统计）、`/jsxsd/kscj/djkscj_list`（11 列等级考试自适应解析）、`/jsxsd/xsks/xsksap_query` + `xsksap_list`（考试安排含 `考场` 字段兼容）、`/jsxsd/pyfa/topyfamx` + `pyfa_query`（培养方案动态学时构成与执行计划）、`/jsxsd/pyfa/pyfajc_query`（教学进度）、`/jsxsd/xsxj/xsyjxx.do`（学业预警）、`/jsxsd/nxsjc/xsjczm` + `xsjcqr`（教材明细聚合）、`/jsxsd/kbcx/kbxx_classroom` + `getJxlByAjax` + `kbxx_classroom_ifr`（`#timetable` 校区/教学楼与空闲教室网格）。 |
| `usc` | 南华大学 | `qzjsxsd` | 已完成真实账号全模块联调验收：`GET /verifycode.servlet` 图形验证码 + 明文表单提交 `POST /Logon.do?method=logon`（双路径 `JSESSIONID` 与 `SERVERID` 会话维持）；`/jsxsd/grxx/xsxx`（个人资料）、`/jsxsd/framework/main_index_loadkb.jsp`（当前周次）、`/jsxsd/xskb/xskb_list.do`（日历周日首列、大节合并与 `备注` 未排课解析）+ `/jsxsd/jxzl/jxzl_query`（校历与入学年份限定 `scope=all`）、`/jsxsd/kscj/cjcx_query` + `cjcx_list`（成绩与绩点统计）、`/jsxsd/kscj/djkscj_list`（考级成绩）、`/jsxsd/xsks/xsksap_query` + `xsksap_list`（考试安排）、`/jsxsd/pyfa/topyfamx` + `pyfa_query`（培养方案含学时构成与执行计划）、`/jsxsd/pyfa/pyfajc_query`（教学进度）、`/jsxsd/xsxj/xsyjxx.do`（学业预警）、`/jsxsd/nxsjcByNhdx/xsjczm` + `xsjcqr`（教材明细聚合）、`/jsxsd/kbcx/kbxx_classroom` + `getJxlByAjax` + `kbxx_classroom_ifr`（校区、教学楼与空闲教室网格）。 |

## 本地运行测试

```sh
cd cloud-functions
go test -v ./...
```
