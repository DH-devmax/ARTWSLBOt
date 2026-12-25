# 旺商聊部署配置：检查和密封备份

这是运维工具，不是第二套聊天运行时。需要 Python 3.10+，仅使用标准库。
在线读取使用现有 Docker Compose 项目中的 PostgreSQL。请在可信的项目根目录执行，
不要在未经审查的分支中加载生产 Compose 配置。

## 只读检查

```sh
python3 tools/wsl_from_zero/extract_deployment.py
```

默认仅查询 `native_deployment` 单例行的修订号和密文长度，不读取密文内容、不写文件。
示例输出：`{"revision": 4, "sealed_bytes": 912}`。修订号不是协议版本；
有存档也不说明当前已启用、登录成功或可以续期。
需要指定其他可信目录或 Compose 文件时可使用 `--project` 和 `--compose-file`。

## 保存密封备份

仅支持 POSIX。预先选择一个权限受限的目录，指定一个不存在的文件名：

```sh
python3 tools/wsl_from_zero/extract_deployment.py --out var/deployment.sealed.json
python3 tools/wsl_from_zero/extract_deployment.py --sealed-file var/deployment.sealed.json
```

第一条在同一只读查询中获取修订号、长度及原始密封值，新建权限不高于 `0600` 的文件。
文件名必须以 `.sealed.json` 结尾，不覆盖已有路径或符号链接。文件中的 `sealed_b64`
是原始密文的 Base64 表示，不是可直接导入的明文配置。即使是密文也不要上传或贴到聊天中。
第二条仅离线检查字段、编码和长度，不连接数据库，也不验证真实性或可恢复性。

工具不接收主密钥、不解密、不读取账号会话，也没有打印凭据、登录、续期或重连功能。
旧的明文输出选项不受支持。配置导入与验收仍走[现有管理流程](../../docs/native-auth.md)。
存储定义见 [005_native_auth.sql](../../internal/database/migrations/005_native_auth.sql)，
密封由 [Go Vault](../../internal/security/security.go) 负责。

## 失败处理

- 找不到部署：先确认选择了正确的 Compose 项目和已保存的部署修订。
- 数据库读取失败：检查服务状态与访问权限。工具不回显数据库错误原文。
- 文件已存在或无法写入：检查目录权限，改用新路径。写入中断的文件不能作为有效备份。
- 格式无效：检查是否为本工具生成的完整密封备份，不要手工修改内容。
