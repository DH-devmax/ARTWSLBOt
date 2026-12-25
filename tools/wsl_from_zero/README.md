# ARTWSLBOt 部署配置抽取工具（从 0 接入器的第一步）

这个目录保存“从 0 写一个旺商聊接入器”所需的工具。当前提供的是 **deployment 抽取脚本**：
它把 ARTWSLBOt 存在 PostgreSQL 里的密封部署配置解密成一份私有 JSON，供后续登录、IM 续期、
NIM 长连接脚本使用。

## 配置到底存在哪里

ARTWSLBOt 不像 AstrBot 那样把 deployment 存在文件或 Vault 目录里，而是全部在 PostgreSQL：

| 数据 | 位置 | 加密 |
| --- | --- | --- |
| 协议部署配置 | 表 `native_deployment`，`singleton = true` 的行，列 `sealed`（bytea） | AES-256-GCM；`nonce(12) + ciphertext + tag`；AAD 为字符串 `native-deployment:v1` |
| 账号原生会话 | 表 `accounts`，列 `credential_sealed`（bytea） | 同一把 `MASTER_KEY`；AAD 为 `native-session:<account_id>` |
| 主密钥 | 项目根目录 `.env` 的 `MASTER_KEY`（base64 编码的 32 字节），由 `compose.yaml` 注入 `api` 服务 | 不落库 |

对应源码：

- `internal/httpapi/native_auth.go`：`loadNativeDeployment()` 执行
  `SELECT sealed,version FROM native_deployment WHERE singleton`，再用
  `Vault.Open("native-deployment:v1", sealed)` 解密。
- `internal/security/security.go`：`NewVault` / `Seal` / `Open` 定义了 AES-256-GCM 格式。
- `internal/database/migrations/005_native_auth.sql`：`native_deployment` 建表。
- `compose.yaml`：`postgres` 服务映射 `127.0.0.1:55439:5432`；`api` 服务读取 `MASTER_KEY`。

`GET /native-deployment` 只返回脱敏摘要（origin、protocol_version、device_id、renewal_available），
不会返回明文密钥或完整配置。

## 前置条件

- Python 3.10+，安装 `cryptography`：
  ```bash
  python3 -m pip install cryptography
  ```
- 在 ARTWSLBOt 项目根目录执行，且 Docker Compose 栈正在运行（脚本会用 `docker compose exec` 调用
  `postgres` 服务里的 `psql`）。
- 或者你已经用任意方式拿到了 `native_deployment.sealed` 的 base64 / 原始字节，用 `--sealed-file`
  或 `--sealed-b64` 跳过 Docker。

## 用法

### 方式一：自动从 Compose 的 PostgreSQL 读取

```bash
cd /path/to/ARTWSLBOt
python3 tools/wsl_from_zero/extract_deployment.py --project . --out deployment.json
```

脚本行为：

1. 读取 `.env` 的 `MASTER_KEY`；
2. 执行
   `docker compose exec -T postgres psql -U wsl_owner -d wsl -Atc "SELECT encode(sealed,'base64') FROM native_deployment WHERE singleton"`；
3. 用 AES-256-GCM + AAD `native-deployment:v1` 解密；
4. 打印非敏感摘要并写出 `deployment.json`（POSIX 下权限 `0600`）。

### 方式二：手动取密文再交给脚本

```bash
docker compose exec -T postgres psql -U wsl_owner -d wsl -Atc \
  "SELECT encode(sealed,'base64') FROM native_deployment WHERE singleton" > sealed.b64

python3 tools/wsl_from_zero/extract_deployment.py \
  --project . --sealed-file sealed.b64 --out deployment.json
```

### 方式三：显式传 MASTER_KEY

```bash
python3 tools/wsl_from_zero/extract_deployment.py \
  --master-key "$(grep '^MASTER_KEY=' .env | cut -d= -f2-)" \
  --sealed-b64 "$(cat sealed.b64)" --out deployment.json
```

## 输出摘要示例

脚本默认只打印非敏感摘要，例如：

```json
{
  "origin": "https://...",
  "protocol_version": "2.8.5",
  "desktop_platform": "windows",
  "device_id": "...",
  "captcha_id": "...",
  "app_key": "...",
  "headers": ["accept", "content-type"],
  "metadata_length": 14,
  "keys_present": {
    "signing_seed": true,
    "body_key": true,
    "message_key": true,
    "server_key": true
  }
}
```

`deployment.json` 是完整明文配置，包含：

`origin`、`headers`、`metadata`（14 个整数）、`signing_seed`、`body_key`、`message_key`、
`server_key`、`captcha_id`、`app_key`、`device_id`、`protocol_version`、`desktop_platform`。

## 安全要求

- `deployment.json` 包含全部协议密钥，**不要提交到 Git、不要发到聊天、不要截图、不要放进工单/日志**。
- 脚本默认只打印摘要；只有显式加 `--print-secrets` 才会输出完整明文。
- 文件写出权限为 `0600`（POSIX）；Windows 下请自行用 ACL 限制访问。
- 抽取完成后建议把 `deployment.json` 放到受控临时目录，用完即删；`MASTER_KEY` 只保留在
  ARTWSLBOt 的 `.env` 中，不要复制到脚本参数历史或 shell history。
- 不要把生产配置用于未授权的真实登录、群发或压力测试。

## 常见错误

| 现象 | 原因 / 处理 |
| --- | --- |
| `MASTER_KEY not found in environment or .../.env` | `.env` 没有 `MASTER_KEY`，或 `--project` 指错了目录 |
| `MASTER_KEY must decode to 32 bytes` | `.env` 里 `MASTER_KEY` 不是 32 字节 base64；用 `openssl rand -base64 32` 生成的值应为 44 字符带 `=` |
| `docker compose psql failed` | Compose 栈没启动，或项目目录不对；在 ARTWSLBOt 根目录重试，或改用 `--sealed-file` |
| `native_deployment table is empty` | WebUI 还没有导入协议配置（`PUT /native-deployment`） |
| `AES-GCM decrypt failed` | `MASTER_KEY` 不匹配、AAD 不是 `native-deployment:v1`，或拿到的不是 `native_deployment.sealed` 列 |
| `sealed value is too short` | `sealed.b64` 被截断或不是 base64 |

## 范围说明

本目录当前只负责 **抽取部署配置**。它不包含登录、IM 续期、NIM 连接或消息收发逻辑；
这些属于后续的 `wsl_from_zero` 运行脚本，应读取本脚本生成的 `deployment.json`。
账号原生会话（`accounts.credential_sealed`）的解密 scope 是 `native-session:<account_id>`，
本脚本不导出会话，避免一次导出过多生产凭据。
