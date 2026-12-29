# S3 API 参考

node 在 `server.s3_addr`（默认 `0.0.0.0:9000`）暴露 S3 兼容数据面。本文覆盖 AWS CLI 用法、支持范围、签名版本、预签名 URL、匿名访问、错误格式和对象事件 Webhook。

## AWS CLI 环境变量

```bash
export AWS_ACCESS_KEY_ID=TESTKEY
export AWS_SECRET_ACCESS_KEY=TESTSECRET
export AWS_DEFAULT_REGION=us-east-1
EP="--endpoint-url http://127.0.0.1:9000"
```

## 常用操作

```bash
# 创建 bucket
aws $EP s3 mb s3://mybucket

# 上传对象
aws $EP s3api put-object \
  --bucket mybucket \
  --key docs/readme.txt \
  --body ./README.md \
  --metadata author=alice,project=demo

# 查看对象 metadata
aws $EP s3api head-object --bucket mybucket --key docs/readme.txt

# 列举对象
aws $EP s3api list-objects-v2 --bucket mybucket --prefix docs/

# 下载对象
aws $EP s3api get-object --bucket mybucket --key docs/readme.txt ./download.txt

# Range 下载
aws $EP s3api get-object \
  --bucket mybucket \
  --key docs/readme.txt \
  --range bytes=0-99 \
  ./partial.txt

# 删除对象
aws $EP s3api delete-object --bucket mybucket --key docs/readme.txt
```

## 支持范围

| 类别 | 操作 |
|---|---|
| Service | `GET /`，ListBuckets |
| Bucket | `PUT /{bucket}`、`DELETE /{bucket}`、`HEAD /{bucket}`、`GET /{bucket}` |
| Bucket probes | `GET /{bucket}?location`、`GET /{bucket}?versioning` |
| List objects | `ListObjectsV2`，支持 `prefix`、`delimiter`、`continuation-token`、`max-keys` |
| Object | `PUT`、`GET`、`HEAD`、`DELETE` |
| Object copy | `PUT` + `x-amz-copy-source` |
| Bulk delete | `POST /{bucket}?delete` |
| Multipart | Create、UploadPart、Complete、Abort、ListParts、ListMultipartUploads |
| Tagging | `PUT/GET/DELETE /{bucket}/{key}?tagging` |
| Metadata | `x-amz-meta-*` 自定义 metadata |
| Integrity | `Content-MD5` 与 `x-amz-checksum-*`（SHA256 / SHA1 / CRC32 / CRC32C / CRC64NVME）校验、持久化与回传；`aws-chunked`（含 trailer 校验和） |
| Conditional | `If-Match`、`If-None-Match`、`If-Modified-Since`、`If-Unmodified-Since`（GET/HEAD/PUT/DELETE，条件判断与写入/删除在同一对象锁内） |
| Object attributes | `GetObjectAttributes`（`ETag`、`ObjectSize`、`StorageClass`、`Checksum`） |
| Multipart checksums | 分片校验和、`COMPOSITE` 与 `FULL_OBJECT` 对象级校验和 |
| Auth | Header SigV4 和 query presigned URL；可选 SigV2（`auth.allow_sigv2`，默认关闭） |
| Anonymous | public-read bucket 的对象级 `GET`/`HEAD` |

不支持或不属于当前目标（请求这些能力时会显式返回 `501 NotImplemented` 的标准 XML `<Error>`，不会静默返回 200）：

- AWS IAM policy、bucket policy、ACL（`?acl`、`?policy` 等子资源）。
- S3 versioning 的真实版本存储（`?versions`、`versionId`、`PutBucketVersioning`）。
- Object Lock、SSE、Lifecycle、Replication、Select、Restore、Torrent 等子资源。
- `UploadPartCopy`（分片复制）。
- `GetObjectAttributes` 的 `ObjectParts` / `RestoreStatus` 属性。
- 匿名列 bucket、匿名写入、匿名删除。

### 条件请求

- `If-Match`：当前对象不存在或 ETag 不匹配（支持逗号分隔多值、`*`）时，GET/HEAD/PUT/DELETE 返回 `412 PreconditionFailed`，不执行读/写/删。
- `If-None-Match`：GET/HEAD 命中当前 ETag（或 `*` 且对象存在）返回 `304 Not Modified`（无 body，带 `ETag`）；PUT/DELETE 条件不满足返回 `412`。
- `If-Modified-Since` / `If-Unmodified-Since` 按 HTTP/S3 规则处理，优先级低于 `If-Match` / `If-None-Match`。
- 条件判断与对象写入/删除在同一个按 key 分片的进程内锁内完成；并发 PUT 的 `If-None-Match: *` / `If-Match` 只有一方成功。

### 校验和（Checksums）

- 支持算法（忽略大小写）：`SHA256`、`SHA1`、`CRC32`、`CRC32C`、`CRC64NVME`。
- `x-amz-checksum-<algo>` 的值是原始二进制摘要的**标准 Base64（带 `=` 填充）**：SHA256 32 字节/44 字符、SHA1 20 字节/28 字符、CRC32/CRC32C 4 字节大端/8 字符、CRC64NVME 8 字节大端/12 字符。
- `PutObject` / `UploadPart` 支持仅 `x-amz-sdk-checksum-algorithm`（服务端计算并保存）或同时带 `x-amz-checksum-<algo>`（先校验格式，格式错返回 `400 InvalidDigest`；再与内容比较，不一致返回 `400 BadDigest`）。校验在临时文件上完成，通过后才原子替换正式对象。
- 校验和（算法、Base64 值、`FULL_OBJECT`/`COMPOSITE`）持久化在 `.s3meta` sidecar 中，重启不丢；旧对象没有校验和时响应头省略，不报错。
- `HeadObject` / `GetObject` 带 `x-amz-checksum-mode: ENABLED`（大小写不敏感）且对象有已存校验和时返回 `x-amz-checksum-<algo>` 与 `x-amz-checksum-type`；带 `Range` 的 `206` 响应不返回全对象校验和头。
- `Content-MD5`：Base64/长度不合法返回 `InvalidDigest`，16 字节合法但内容不符返回 `BadDigest`。
- Multipart：`CreateMultipartUpload` 解析 `x-amz-checksum-algorithm` / `x-amz-checksum-type` 并记入会话；`UploadPart` 校验并保存分片摘要、响应头回传；`CompleteMultipartUpload` 核对 XML 中各分片声明的 `Checksum*` 字段，按类型计算对象级校验和并在 XML 返回 `Checksum*` 与 `ChecksumType`（`COMPOSITE`：按 PartNumber 升序拼接各分片原始摘要后再用同算法哈希；`FULL_OBJECT`：对最终完整对象字节计算）。`ETag` 与校验和互不混写。
- `GetObjectAttributes`（`GET /{bucket}/{key}?attributes`）：属性列表来自请求头 `x-amz-object-attributes`，只返回被请求的 `ETag`、`ObjectSize`、`StorageClass`、`Checksum` 子字段；缺失或未知属性返回 `400 InvalidRequest`。

### aws-chunked 流式上传

- 支持 `Content-Encoding: aws-chunked`，按 `<hex-size>[;chunk-signature=...]\r\n<data>\r\n` 逐块解码，最终只保存去掉分块/trailer 包装的纯对象字节；`x-amz-decoded-content-length` 存在时校验长度，未知长度（HTTP chunked 或缺少该头）也支持。
- `STREAMING-UNSIGNED-PAYLOAD-TRAILER`：解析并校验 `x-amz-trailer` 中的 `x-amz-checksum-<algo>`（含 CRC64NVME），摘要不符返回 `400 BadDigest`，缺失/非法返回显式 400；校验和会持久化到对象并在响应头回传。
- `STREAMING-AWS4-HMAC-SHA256-PAYLOAD` / `STREAMING-AWS4-HMAC-SHA256-PAYLOAD-TRAILER`：按 SigV4 链式签名验证每个 chunk（以及 trailer 模式下的 `x-amz-trailer-signature`），失败返回 `403 SignatureDoesNotMatch`；无法取得 SigV4 签名材料时返回 `501 NotImplemented`，不会跳过验签。
- 未知或不支持的 trailer 校验算法返回 `400 InvalidRequest`，不会忽略。

## 签名版本

默认仅接受 Signature Version 4（header 或 query presigned）。旧客户端若只能发 Signature Version 2，可在 node 配置中显式开启：

```yaml
auth:
  allow_sigv2: true   # 默认 false
```

注意：v2 用 HMAC-SHA1、不签请求体、无 region/service scope，安全性明显弱于 v4；v2 + aws-chunked 的 payload 完整性完全依赖 aws-chunked 解码器校验。仅在必须兼容仅支持 v2 的客户端时开启。

## 预签名 URL

业务服务应优先使用 private bucket 加短 TTL 预签名 URL 暴露用户直链：

```bash
aws $EP s3 presign s3://mybucket/docs/readme.txt --expires-in 300
```

服务端会按 query SigV4 校验 `X-Amz-*` 参数。不要把完整预签名 URL 写入日志，因为 query string 中包含签名材料。

## public-read 直链与匿名访问矩阵

`public-read` bucket 只允许匿名对象级读取：

```bash
curl -I http://127.0.0.1:9000/public-bucket/path/file.txt
curl -o file.txt http://127.0.0.1:9000/public-bucket/path/file.txt
```

匿名访问矩阵：

| 请求 | private | public-read |
|---|---:|---:|
| `GET /bucket/key` | 403 | 200 或对象错误 |
| `HEAD /bucket/key` | 403 | 200 或对象错误 |
| `GET /bucket` list | 403 | 403 |
| `PUT/DELETE/POST` | 403 | 403 |
| `?tagging`、multipart 子资源 | 403 | 403 |

## 错误格式

S3 API 错误统一返回标准 XML：

```xml
<Error>
  <Code>AccessDenied</Code>
  <Message>access denied</Message>
  <Resource>/bucket/key</Resource>
  <RequestId>req-...</RequestId>
</Error>
```

每个 S3 响应都会带 `x-amz-request-id`，该 ID 也会出现在错误 XML 和访问日志中。

## 事件钩子（Webhook）

Hook manager 从 node 数据库的 `hook_configs` 表加载启用的 Webhook 配置。对象创建、对象删除和 multipart complete 会投递事件。

事件示例：

```json
{
  "type": "ObjectCreated",
  "bucket": "mybucket",
  "key": "docs/readme.txt",
  "size": 1234,
  "etag": "5d41402abc4b2a76b9719d911017c592",
  "metadata": {
    "author": "alice"
  },
  "credential_id": 1,
  "timestamp": "2026-06-19T12:00:00Z"
}
```

投递规则：

- 投递为异步后台任务，不阻塞 S3 响应。
- 队列满会丢弃事件并记录 warning。
- 非 2xx、连接失败或超时会按 `hooks.max_retry` 指数退避重试。
- 禁用的 hook config 不会投递。

Panel 节点详情页和 `/api/admin/nodes/{id}/webhooks` 已提供 webhook 草稿 CRUD，事件类型使用 `ObjectCreated` / `ObjectDeleted` 显式选择。修改只有在管理员发布草稿且 node 成功应用后才替换运行时 hook 集合；不要直接修改 node 的 `hook_configs` 绕过 Panel 权威状态。
