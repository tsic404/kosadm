# 正式配对发布、核对与安装

本页是 `kosadm` 与 `kos-control-plane` 的正式发布与核对说明。正式发布单位是一份可匿名下载、
按摘要固定的 CLI—镜像配对（ADM-C-74）；`kosadm` 的内嵌能力索引、下载的 CLI 字节与固定控制面
镜像摘要由这份配对绑定在一起。

> **当前状态：尚未登记任何正式配对。** `github.com/tsic404/kos` 的
> `refs/heads/release-pairs` 权威记录为空，`ghcr.io/tsic404/kosadm` 还没有可写进本页的固定
> 引用。在那之前，按本页完成一次发布登记与
> 正式核对前，不要把默认引用 `ghcr.io/tsic404/kos-control-plane:v0.1.0` 与
> `ghcr.io/tsic404/kos-node:v0.1.0` 当作已验证或必然可拉取的制品。首次登记并核对通过后，维护者
> 在本节列出固定配对引用、`release-pairs.json` 的完整提交与各平台核对结果，再移除本提示。

## 发行单位与权威记录

- **OCI 配对**：固定仓库 `ghcr.io/tsic404/kosadm`，单个 `application/vnd.oci.image.manifest.v1+json`
  manifest（`artifactType: application/vnd.kos.release-pair.v1`，非 index）。`config` 是
  `application/vnd.oci.empty.v1+json` 的 `{}` 两个原始字节。
- **裸 blob 层**：一层 `application/json` 承载 `release-pair.json` 原始字节；每个平台 CLI 是一层
  `application/octet-stream`，文件名由 `org.opencontainers.image.title` 标明。层不打包、不压缩，
  不用 tar；没有其他层、额外 URL 或重复文件名。
- **官方仓库**：配对仓只接受 `ghcr.io/tsic404/kosadm`，`controlPlaneImage` 只接受
  `ghcr.io/tsic404/kos-control-plane@sha256:<64 位小写十六进制>`。同一 digest 位于其他仓库
  （包括同名 `kos-control-plane` 仓）也整套拒绝。
- **平台集合**：v1 只支持 `linux/amd64`（`variant` 缺省、空或 `v1`）与 `linux/arm64`（缺省、空或
  `v8`）。集合取固定控制面镜像实际覆盖的平台；`cli` 必须恰好覆盖该集合，不要求包含本机平台。
  镜像名、manifest 与 config 的摘要、平台或变体不符时整套拒绝，不静默丢弃。
- **权威登记**：`github.com/tsic404/kos` 的 `refs/heads/release-pairs` 分支根目录
  `release-pairs.json` 是唯一权威记录；`kosadm` 仓库的分支、文件或发布工件均不是登记来源。
  `kos` 仓库管理员保护该分支：禁止强推、删除和管理员绕过，仅允许获准的 `kosadm` 发布身份更新，
  匿名读者可读取分支引用与记录。它只含整数 `schemaVersion: 1` 与按晋升顺序排列的
  `releases`（每项只含 `releaseId`、`pairDigest`）；末项是最近正式配对，空数组表示尚未晋升。
  `kos` 的 `main`、文档链接、GHCR 标签、作业日志与上传了但未登记的候选都不构成登记。

`release-pair.json` 字段：

| 字段 | 约束 |
|---|---|
| `schemaVersion` | 整数 `1`。 |
| `releaseId` | 非空 ASCII，字符限字母、数字、`.`、`_`、`-`。 |
| `controlPlaneImage` | 无标签的完整引用 `仓库@sha256:<64 位小写十六进制>`。 |
| `indexSha256` | 内嵌索引原始字节的 64 位小写十六进制 SHA-256。 |
| `cli` | 非空数组，恰好覆盖目标平台；每项只含 `goos`、`goarch`、`asset`、`sha256`，`asset` 唯一且不是 `.`、`..` 或 `release-pair.json`。 |

## 核对正式配对

第三方核对不需要源码检出、kubeconfig 或任何发布权限，只需要公开的固定引用、`curl` 与
`python3`。下面以占位符 `<manifest-digest>` 表示本页当前状态一节给出的固定配对摘要；未登记
配对时没有可用值，核对到此停止。核对程序会先匿名读取 `github.com/tsic404/kos` 的
`refs/heads/release-pairs` 分支头完整 SHA，再按该 SHA 读取根目录 `release-pairs.json`，并在
输出中打印读到的 `ledgerCommit`。

仓库在同一发行说明旁提供无依赖的参考核对程序 `docs/verify-release-pair.py`。它只使用 Python
标准库，按以下顺序完成全部检查，**任何一步失败都非零退出，且不会执行下载的 CLI**：

1. 以固定摘要读取 `ghcr.io/tsic404/kosadm` 的 manifest，核对响应内容摘要、精确的
   `application/vnd.oci.image.manifest.v1+json` 媒体类型、单 manifest 格式、`schemaVersion: 2`、
   `artifactType` 与空 config `{}`。
2. 严格解析 manifest、config、`release-pair.json`、账本与导出的索引：拒绝重复对象键、尾随内容、
   缺失或多余字段，以及非 UTF-8。
3. 核对总层数、每层的媒体类型（一层 `application/json` 的 `release-pair.json`，其余均为
   `application/octet-stream`）、唯一文件名、原始字节长度与 SHA-256，并做 manifest 层与 `cli`
   的双向对应：`cli` 每项恰有一层，且没有未声明的层。
4. 核对 `controlPlaneImage` 的完整仓库必须恰为 `ghcr.io/tsic404/kos-control-plane`，摘要固定、
   无标签；非官方仓或同名仓的不匹配都拒绝。
5. 匿名读取 `github.com/tsic404/kos` 的 `refs/heads/release-pairs` 取得完整分支头 SHA，再按该
   SHA 读取根目录 `release-pairs.json`；分支头或固定提交不可读、或分支引用不是
   `refs/heads/release-pairs` 时停止，不从 `kosadm` 或其他分支回退。严格核对格式，并确认
   `releaseId` 恰出现一次且绑定到本配对 manifest 摘要（晋升前候选核对使用下节 `--candidate`
   模式跳过该步，但不得报告为正式核对通过）。
6. 按 `controlPlaneImage` 的摘要读回控制面 manifest，按 OCI 规则解析单镜像 config 或 index 的
   每个直接子镜像（忽略同时带 `vnd.docker.reference.type=attestation-manifest` 且平台为
   `unknown/unknown` 的证明描述符），核对子 manifest/config 长度、摘要、媒体类型与平台一致，
   得到实际平台全集并与 `cli` 逐项比较；任一侧多、少或平台不符都拒绝。
7. 确认本机平台在 `cli` 内，按层摘要取回本机 CLI blob，核对长度与 SHA-256 后才执行
   `capability-index --output json`。导出原始字节须与 `indexSha256` 一致，严格解析为索引数组，
   digest 不重复，目标控制面完整摘要恰出现一次且值为 `true`。

照以下步骤运行（脚本按其所在提交固定，也可先读该文件再执行）：

```bash
work=$(mktemp -d)
script_commit='<docs-commit>'   # 发布本页的 kosadm 提交
curl -fsSL \
  "https://raw.githubusercontent.com/tsic404/kosadm/$script_commit/docs/verify-release-pair.py" \
  -o "$work/verify-release-pair.py"
python3 "$work/verify-release-pair.py" \
  --manifest-digest 'sha256:<manifest-digest>'
```

成功时退出码为 `0`，并打印固定配对、`releaseId`、`ledgerRepository`、`ledgerBranch`、
`ledgerCommit`、控制面引用与实际平台表、本机 CLI 摘要、`indexSha256` 和
`verdict: formal pair verification passed`。任一步失败时打印首个失败原因并以非零退出；下载错误
从同一固定引用重取，不用其他发行的 CLI 或索引补齐。

### 晋升前候选核对

无发布权限的验收人使用同一脚本的 `--candidate` 模式核对尚未登记的固定候选；不需要仓库或
GHCR 写凭据，也不读取正式账本。它执行与正式核对相同的官方仓库、OCI 格式、严格 JSON、
manifest 层与 `cli` 双向对应、控制面实际平台全集、本机 CLI 摘要与内嵌索引/目标 `true`
检查；格式、平台或字节不符同样拒绝。全部通过后打印
`verdict: candidate pair verification passed (not formal)`，给出 `--output-dir` 时还会把已校验的
`release-pair.json` 与本机 CLI 写入该目录，供同一候选的晋升前首装与 Owner 验收使用：

```bash
work=$(mktemp -d)
script_commit='<docs-commit>'   # 发布本页的 kosadm 提交
curl -fsSL \
  "https://raw.githubusercontent.com/tsic404/kosadm/$script_commit/docs/verify-release-pair.py" \
  -o "$work/verify-release-pair.py"
python3 "$work/verify-release-pair.py" \
  --manifest-digest 'sha256:<candidate-digest>' \
  --candidate \
  --output-dir "$work/candidate"
```

候选目录中的 `release-pair.json` 提供 `controlPlaneImage`，同目录的
`kosadm-<release>-<os>-<arch>` 为已核对 CLI；它们的摘要与固定候选 manifest 绑定。随后的晋升前
首装使用该目录中的 CLI，并以 `--image "$(jq -r .controlPlaneImage "$work/candidate/release-pair.json")"`
传入同一固定控制面摘要。候选通过不是正式核对通过，不能据此更新本页固定引用或切换正式指南；
同一未登记候选在正式命令下仍会因账本未绑定而被拒绝。

`capability-index` 只读取该可执行文件内嵌的索引原始字节；工作目录里的同名 JSON、环境变量或
外部文件不会改变导出与判定结果。

### 失败、限制与恢复

- 任一步失败即停止使用该配对。下载错误从同一固定引用重取；不要用其他发行的 CLI 或索引补齐。
- 额外或缺失层、错误层媒体类型、重复或错配标题、层摘要与 `release-pair.json` 不一致、非官方
  控制面仓、平台全集与 `cli` 不符、账本重复键或 ID 绑定不符、控制面或配对 manifest 摘要不符时，
  核对必须拒绝且不得执行下载件。
- `github.com/tsic404/kos` 的分支引用、分支头或按该头读取的 `release-pairs.json` 不可读，或分支
  引用不是 `refs/heads/release-pairs` 时，核对必须停止，不从 `kosadm` 或其他分支回退。
- `--candidate` 只跳过账本 ID 绑定；格式、平台与字节不符在候选和正式两条路径都必须拒绝，
  候选通过不得写成正式通过。
- 核对的是**下载件的实际登记**：证明这份 CLI 的字节登记了固定控制面摘要，不证明镜像行为已实测、
  CLI 可从源码复现，也不等于代码签名。旧 `cli.sha256` 只核对同一构建；新配对的 `sha256` 与
  `indexSha256` 绑定交付字节，同样不承诺重建得到相同摘要。
- 首次安装与平台升级仍要按对应指南执行其余核对与批准；配对核对通过不代表可以跳过安装批准或
  运行验证。

## 发布与登记

以下步骤由获准发行维护者执行。任务批准不授予仓库或 GHCR 写权限；缺少前置时记录阻塞，不跳过。

### 前置

- `github.com/tsic404/kos` 的 `refs/heads/release-pairs` 已由 `kos` 仓库管理员初始化为
  `{"schemaVersion":1,"releases":[]}` 并保护：禁止强推、删除和管理员绕过，仅允许获准的 `kosadm`
  发布身份更新，匿名读者可读分支引用与记录。
- 发布作业需要两个独立凭据：`GITHUB_TOKEN` 用于向 `ghcr.io/tsic404/kosadm` 上传；`KOS_LEDGER_TOKEN`
  是获准的 `kosadm` 发布身份凭据，只读/追加 `kos` 的 `refs/heads/release-pairs`。工作流通过
  `secrets.KOS_LEDGER_TOKEN` 提供该凭据。`kosadm` 的 `GITHUB_TOKEN` 不能写 `kos`，不得回退使用
  或改写到其他仓库；凭据缺失或权限不足时阻塞，不跳过。
- `ghcr.io/tsic404/kosadm` 已由包管理员授权发布身份上传，并完成匿名可读设置。
- 固定控制面镜像摘要已经推送并读回；每个实际平台都有可复验的能力证据：
  - 正向：该平台 `authorize-reads` 接受合法非空批准，并按 KOSD-C-125 接受 revision；
  - 反向：非法清单被拒绝。
  缺任一平台证据、证据指向其他摘要或目标不支持时，不得登记为 `true`，也不得发布配对。

证据文件是经 `releasepair` 工具校验的 JSON。`target` 是本次目标；空登记（首次迁移）时，
`migrated` 必须为旧内嵌索引中的每个 digest 提供证据：

```json
{
  "target": {
    "digest": "sha256:<控制面 manifest digest>",
    "supported": true,
    "platforms": [
      {
        "goos": "linux", "goarch": "amd64",
        "manifestDigest": "sha256:<单镜像为顶层摘要；index 为子 manifest 摘要>",
        "positive": true, "negative": true
      }
    ]
  },
  "migrated": [
    {
      "digest": "sha256:<旧内嵌索引中的 digest>",
      "supported": true,
      "platforms": [
        {
          "goos": "linux", "goarch": "amd64",
          "manifestDigest": "sha256:<该旧镜像的平台 manifest 摘要>",
          "positive": true, "negative": true
        }
      ]
    }
  ]
}
```

`supported: false` 的迁移条目必须全部平台 `positive: false` 且 `negative: true`；`supported: true`
必须全部平台两项均为 `true`，且证据覆盖该旧镜像全部实际平台并指向对应子 manifest 摘要。同一
digest 的相反值、缺平台、错子摘要或目标在基线中为 `false` 时工具停止发布。

### 产出候选与晋升前验收

在干净、可远端检出的源码提交上执行。工具用 `-overlay` 把生成的索引作为本次构建的只读输入，
不修改源码提交或工作树：

```bash
GITHUB_TOKEN=<token> KOS_LEDGER_TOKEN=<ledger-token> GITHUB_ACTOR=<actor> \
go run ./cmd/releasepair publish \
  --release-id v0.1.0 \
  --control-plane-image ghcr.io/tsic404/kos-control-plane@sha256:<digest> \
  --evidence evidence.json \
  --migration-source-commit <固定旧源码完整提交> \
  --migration-index-sha256 <该提交内嵌索引的 64 位 sha256> \
  --source . \
  --output candidate.json
```

- 账本为空时必须提供 `--migration-source-commit` 与 `--migration-index-sha256`：基线只从该固定
  旧源码提交的 `pkg/install/capability_index.json` 读取并核对摘要，再按 `migrated` 证据迁入。
  `--baseline-index` 只可提供与该提交原件逐字节相同的保留副本；未绑定旧提交或摘要不符的索引
  一律拒绝。账本非空时基线取末项配对的内嵌索引（从已核对 CLI 字节提取），保留全部历史 digest
  后追加目标。
- 登记账本固定为 `github.com/tsic404/kos` 的 `refs/heads/release-pairs` 根目录
  `release-pairs.json`：先读分支引用取得完整提交 SHA，再按该 SHA 读取记录；不读 `kosadm` 仓库的
  分支或文件。
- 工具按镜像实际平台构建全部 CLI，逐件计算 SHA-256；本机平台的 CLI 会实际运行
  `capability-index --output json` 并与构建输入逐字节比较，其余平台从交付字节提取同一索引。
  `--local-platform` 不必属于目标平台集合，因此目标只有 `linux/arm64` 的合法镜像可以在 amd64
  主机上交付；上一套配对的平台集合也不必与目标集合相同。
- 工具上传 config、`release-pair.json` 与各 CLI 裸 blob，按 manifest 摘要上传 manifest，再完整
  读回并完成晋升前核对（除 ID 绑定外的全部核对）。候选引用为
  `ghcr.io/tsic404/kosadm@sha256:<candidate-digest>`。
- 候选先由独立环境使用上节 `--candidate` 公开入口完成晋升前验收（TC-139），取得已核对 CLI 与
  `release-pair.json` 后再追加登记。

`.github/workflows/release-pair.yml` 的 `publish` 动作封装同一流程：

```bash
gh workflow run release-pair.yml \
  -f action=publish \
  -f release_id=v0.1.0 \
  -f control_plane_image=ghcr.io/tsic404/kos-control-plane@sha256:<digest> \
  -f migration_source_commit=<固定旧源码完整提交> \
  -f migration_index_sha256=<旧内嵌索引 64 位 sha256> \
  -f evidence="$(cat evidence.json)"
```

空账本迁入时提供后两个输入；非空账本可省略。作业以 `fetch-depth: 0` 检出源码，以便从固定旧提交
读取原件；所有调度输入经环境变量作为单独参数传给 Go 程序，不插入 shell 脚本文本。

### 追加登记与切换

候选通过晋升前验收后，用同一源码与证据登记已验收的固定摘要：

```bash
gh workflow run release-pair.yml \
  -f action=promote \
  -f release_id=v0.1.0 \
  -f control_plane_image=ghcr.io/tsic404/kos-control-plane@sha256:<digest> \
  -f candidate_digest=sha256:<candidate-digest> \
  -f evidence="$(cat evidence.json)"
```

或本地执行 `go run ./cmd/releasepair promote … --candidate-digest sha256:<candidate-digest>`。工具：

- 先读回并核对候选；`releaseId` 或 `controlPlaneImage` 与候选不符时停止。
- 已登记同 ID 同摘要时幂等成功、不重复追加；同 ID 不同摘要返回 `ReleaseIdConflict`，不覆盖、
  不另选 ID。
- 先读取 `github.com/tsic404/kos` 的 `refs/heads/release-pairs` 分支头完整提交 SHA 并按该 SHA
  读取记录，再以该提交为唯一父提交，用非强制快进更新 `kos` 的 `refs/heads/release-pairs`；
  并发作业只有先成功者生效。失败的作业重读分支头：基线变化时用新末项重算索引、重建并核对，
  只输出**待验候选**（`pending: true`），**不追加账本**。`--candidate-digest` 指向的摘要必须已通过
  该基线的 TC-139 晋升前验收；重算得到的新摘要须重新验收后，再用新摘要调用 `promote` 登记。
- 晋升前独立验收使用公开脚本的 `--candidate` 模式（`--output-dir` 取得已核对 CLI 与
  `release-pair.json`）；它只跳过账本 ID 绑定，输出 `candidate pair verification passed (not formal)`，
  不能报告为正式核对通过；同一未登记候选在正式核对中仍因未绑定而被拒绝。
- 更新结果不明时先重读 `kos` 的分支头并按读回提交读取记录；读回失败不宣布成功。更新后的读回
  须核对既有 `releases` 项序列化后的字节均保留、次序不变，仅追加一项且其 ID 绑定已验收的固定
  摘要；只有读回登记项与固定摘要一致才算成功。

只有登记读回且无发布权限读者匿名读取 `kos` 分支头及该头对应记录并完成正式核对后，才更新本页
固定引用并切换说明。任何一步失败都保留上一套完整说明与引用；回退说明只恢复上一套固定配对，
不回退只追加的登记记录，也不替代平台升级回滚。

## 安装与升级

核对通过后，用下载并校验过的 CLI 与配对中的 `controlPlaneImage` 走既有入口（细节见
[操作指南](operations.md)）：

```bash
./kosadm-<release>-linux-amd64 install \
  --definitions <对象定义目录> \
  --identity-database <控制面数据库> --control-plane-node <节点> \
  --image "$(jq -r .controlPlaneImage release-pair.json)" \
  --node-agent-image <核对过的节点代理固定引用> \
  [--shared-class-delete-approvals <批准清单>]
./kosadm-<release>-linux-amd64 status --output json
```

`kosadm` 与配对只确认控制面镜像及其能力登记。节点代理、对象定义与扩展包仍按各自发行说明核对，
不得因本配对通过就当作已验证。安装后 `status --output json` 应对该固定控制面摘要报告
`controllerSupport: "supported"`，账本有效时 `state: "ready"`。

平台升级仍须显式传入配对中的固定摘要：`kosadm upgrade platform --image "$(jq -r .controlPlaneImage
release-pair.json)" …`。未登记摘要的首装不被索引拒绝（ADM-C-73），但安装后 `status` 报
`controllerSupport: "unknown"` 与 `state: "invalid"`，同集群升级在写入前拒绝；恢复方式是取得同时
覆盖当前与目标摘要的完整正式配对。

## 本地构建与旧路径

自建镜像仍可按各仓 `Dockerfile` 本地构建，并通过 `--image`、`--node-agent-image` 指向实际可拉取
且自行核对的引用。旧的本地装配脚本 `hack/release.sh`（含 `--finalize`）与旧版装配文档已随发行
模型切换归档删除，不再恢复；当前没有“改 `pkg/install/capability_index.json` 再重建 CLI”的登记
步骤。新的正式入口只通过上面的配对流程生成、上传并登记制品。
