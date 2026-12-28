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
- `ghcr.io/tsic404/kosadm` 已由包管理员授权发布身份上传，并完成匿名可读设置。
- 固定控制面镜像摘要已经推送并读回；每个实际平台都有可复验的能力证据：
  - 正向：该平台 `authorize-reads` 接受合法非空批准，并按 KOSD-C-125 接受 revision；
  - 反向：非法清单被拒绝。
  缺任一平台证据、证据指向其他摘要或目标不支持时，不得登记为 `true`，也不得发布配对。
- 发布使用两个独立凭据：`GITHUB_TOKEN` 仅用于向 `ghcr.io/tsic404/kosadm` 上传/读回，固定权限
  为 `contents: read`、`packages: write`、`id-token: none`；`KOS_LEDGER_TOKEN` 是获准的 `kosadm`
  发布身份凭据，**只注入登记步骤**，用于只读/追加 `kos` 的 `refs/heads/release-pairs`。`kosadm` 的
  `GITHUB_TOKEN` 不能写 `kos`，不得回退使用或改写到其他仓库；凭据缺失或权限不足时阻塞，不跳过。
- 一次性文档/入口迁移另需 `KOSADM_DOCS_TOKEN`（最小 `contents: write` 凭据），仅用于提交并推送
  `docs/release.md`，绝不使用 `KOS_LEDGER_TOKEN`，也绝不把只读 `GITHUB_TOKEN` 的 `contents: read`
  当作写权限。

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

### 受保护发布作业（ADM-C-75）

`.github/workflows/release-pair.yml` 是唯一的发布入口，只能由 `workflow_dispatch` 触发，不从
`push`、PR、计划任务或 `main` 合并自动触发。调度输入：

- `source_ref`：已存在、可检出的提交、标签或分支，CLI 与索引只从该引用构建；
- `release_id`：唯一发布标识；
- `control_plane_image`：完整摘要固定引用 `ghcr.io/tsic404/kos-control-plane@sha256:...`，工作流
  只读取该摘要，绝不重建或重新发布控制面镜像；
- `evidence`：平台能力证据 JSON；
- `migration_source_commit` / `migration_index_sha256`：空账本首次迁移时固定旧提交及其索引摘要。

工作流先运行独立的无凭据 `preflight` 作业：在任何带令牌的作业或步骤之前，完整校验全部调度
输入，包括 `source_ref`、`release_id`、固定摘要的 `control_plane_image`、证据 JSON 的严格解析
与目标/迁移平台证据一致性，以及 `migration_source_commit` / `migration_index_sha256` 的成对
约束；该作业不接收 `GITHUB_TOKEN`、`KOS_LEDGER_TOKEN` 或 `KOSADM_DOCS_TOKEN`，也不访问
registry 或账本。非法输入会使流水线在触及任何密钥前失败。

随后运行独立的 `authorize` 作业：只根据 `github.actor` 与批准的维护者名单
`vars.RELEASE_MAINTAINERS`（或 `admin`/`maintain` 仓库角色）判断身份，不采用提交作者、`sourceRef`
作者、fork 或包权限。未获授权时预检失败并输出 `ReleaseMaintainerUnauthorized`，受保护的 `publish`
作业不会启动，任何发布密钥步骤都不会执行。`publish` 作业再使用受保护的
`release-publish` environment 作为第二道批准门；其固定默认权限为 `contents: read`、
`packages: write`、`id-token: none`。

`publish` 作业按固定顺序执行，不拆成可单独跳步的发布/晋升作业：

1. 再次确认发布身份与环境批准，并从已通过预检的 `source_ref` 检出源码；
2. 从该源码构建 CLI 与索引，核对每个平台的正向/反向能力证据；
3. 按输入控制面摘要组装 OCI 配对；
4. 上传并读回 manifest、层与 `release-pair.json`；
5. 完成晋升前核对（ADM-C-74）；
6. 读取 `kos` 的 `refs/heads/release-pairs` 分支头并在该 SHA 上记录；
7. 以该 SHA 为唯一父提交，非强制快进追加登记；
8. 从新分支头读回并核对固定提交与追加记录；
9. 以无凭据的匿名读者完成正式核对。

`KOS_LEDGER_TOKEN` 只注入第 7 步的登记步骤，不进入构建、组装、上传、能力证据、公开核对或
迁移步骤；日志、工件与错误信息不得泄露密钥。`GITHUB_TOKEN` 只上传/读回
`ghcr.io/tsic404/kosadm`，不能写 `kos` 或其他仓库。发布作业**不**切换 `docs/release.md`，也**不**
删除或迁移旧的 `hack/release.sh --finalize` 入口。

本地等价命令：

```bash
GITHUB_API_URL=https://api.github.com \
go run ./cmd/releasepair preflight \
  --release-id v0.1.0 \
  --control-plane-image ghcr.io/tsic404/kos-control-plane@sha256:<digest> \
  --evidence evidence.json \
  --source-ref <ref> \
  --migration-source-commit <固定旧源码完整提交> \
  --migration-index-sha256 <该提交内嵌索引的 64 位 sha256>

GITHUB_TOKEN=<token> GITHUB_ACTOR=<actor> \
go run ./cmd/releasepair authorize --source-ref <ref>

GITHUB_TOKEN=<token> GITHUB_ACTOR=<actor> \
go run ./cmd/releasepair prepare \
  --release-id v0.1.0 \
  --control-plane-image ghcr.io/tsic404/kos-control-plane@sha256:<digest> \
  --evidence evidence.json \
  --source-ref <ref> \
  --migration-source-commit <固定旧源码完整提交> \
  --migration-index-sha256 <该提交内嵌索引的 64 位 sha256> \
  --source . \
  --output candidate.json

GITHUB_TOKEN=<token> KOS_LEDGER_TOKEN=<ledger-token> GITHUB_ACTOR=<actor> \
go run ./cmd/releasepair promote \
  --release-id v0.1.0 \
  --control-plane-image ghcr.io/tsic404/kos-control-plane@sha256:<digest> \
  --candidate-digest sha256:<candidate-digest> \
  --evidence evidence.json \
  --source-ref <ref> \
  --fail-on-pending \
  --output register.json

GITHUB_API_URL=https://api.github.com \
go run ./cmd/releasepair verify-formal \
  --release-id v0.1.0 \
  --control-plane-image ghcr.io/tsic404/kos-control-plane@sha256:<digest> \
  --candidate-digest sha256:<candidate-digest> \
  --expected-ledger-commit <登记后分支头完整 SHA> \
  --formal-evidence formal-evidence.json \
  --output formal-summary.json
```

- `prepare` 只使用 `GITHUB_TOKEN` 与匿名账本读取，显式拒绝 `KOS_LEDGER_TOKEN`；空账本时必须提供
  `--migration-source-commit` 与 `--migration-index-sha256`，基线只从该固定旧源码提交的
  `pkg/install/capability_index.json` 读取并核对摘要。`--baseline-index` 只可提供与该提交原件逐字节
  相同的保留副本。账本非空时基线取末项配对的内嵌索引。
- `promote` 先读回并核对候选；`releaseId` 或 `controlPlaneImage` 与候选不符时停止。已登记同 ID
  同摘要时幂等成功、不重复追加；同 ID 不同摘要返回 `ReleaseIdConflict`，不覆盖、不另选 ID。
- 登记前先读 `kos` 的 `refs/heads/release-pairs` 分支头完整提交 SHA 并按该 SHA 读取记录，再以
  该提交为唯一父提交非强制快进追加。并发作业只有先成功者生效；旧父提交更新失败时，作业重读
  分支头，按新末项重算索引、重建、重新核对并重新验收。基线在登记前变化时 `--fail-on-pending`
  使作业失败并输出**待验候选**（`pending: true`），**不追加账本**；该新摘要须重新通过 TC-139
  晋升前验收后再登记。
- 更新结果不明时先重读 `kos` 分支头并按读回提交读取记录，读回失败不宣布成功、不盲目追加。
  更新后的读回须核对既有 `releases` 项字节与次序均保留，仅追加一项且其 ID 绑定已验收的固定
  摘要；只有读回登记项与固定摘要一致才算成功。失败发生在登记前时绝不追加；登记确认后只追加的
  记录永不删除或回滚，后续读回/正式核对失败只阻塞文档迁移。
- 发布结果记录工作流运行、操作者与批准、`sourceRef` 与控制面摘要、每平台 manifest 与证据、
  OCI manifest 摘要、登记前后分支头与固定记录，以及匿名读者正式核对证据。发布者身份与匿名读者
  分离，读者不需要任何密钥或 GHCR 写权限。
- 重试时修正 `releaseId`、`sourceRef` 或控制面摘要，并重新读取、计算、构建与核对；不得复用
  不匹配的旧候选或旧账本基线。

### 一次性受保护文档/旧入口迁移

正式核对通过后，另由 `.github/workflows/release-docs-migration.yml` 执行一次性迁移；它同样是
`workflow_dispatch`，使用受保护的 `release-docs-migration` environment，权限仅为
`contents: read`，并使用 `KOSADM_DOCS_TOKEN`（最小 `contents: write`）提交和推送
`docs/release.md`。它不接收 `KOS_LEDGER_TOKEN`，也绝不把 `GITHUB_TOKEN` 的 `contents: read` 当作
写权限。

工作流先运行不接触 `KOSADM_DOCS_TOKEN` 的 `authorize` 作业：按批准的维护者名单检查
`github.actor`，并以无凭据匿名读者路径把迁移证据与官方账本核对，然后才启动带文档写令牌的
`migrate-docs` 作业。正式核对证据必须包含 `releaseId`、`controlPlaneImage`、`manifestDigest`
与 `ledgerCommit`；工具会按该 `ledgerCommit` 匿名读取 `kos` 的 `release-pairs.json`，确认该 ID
确实绑定所声明的固定配对摘要，重新执行同一套匿名读者正式核对（控制面镜像、平台、索引导出），
并拒绝伪造、错 release ID、错控制面摘要、错 manifest 摘要或未登记/错误提交的证据。迁移作业
再次执行相同核对后才写文件；`--docs-path` 只接受规范相对路径 `docs/release.md`，绝对路径、
别名或其它文件一律拒绝且不写入。

迁移步骤只更新 `docs/release.md`，移除旧的 `hack/release.sh --finalize` 活动入口及“改
`pkg/install/capability_index.json` 再重建 CLI”的登记重建指引，然后才发布新指南；任一步失败都
保留旧指南与固定引用。迁移证据记录受保护变更、最小写权限使用、文档版本与旧入口移除结果。

> 历史说明：本仓库基线提交 `4fb0ef5` 中已经没有 `hack/release.sh`；`git log -- hack/release.sh`
> 显示 `c46bb66`（`revert: remove the local release assembly script`）删除了 `0eaa732` 引入的
> 752 行脚本。本 PR 不隐式恢复或删除该脚本，只记录这段历史，并由上述受保护迁移负责更新文档中的
> 旧入口说明。

本地等价迁移命令：

```bash
GITHUB_API_URL=https://api.github.com \
go run ./cmd/releasepair verify-formal-evidence \
  --release-id v0.1.0 \
  --formal-evidence formal-evidence.json \
  --local-platform linux/amd64 \
  --output verify-evidence-summary.json

GITHUB_TOKEN=<read-token> KOSADM_DOCS_TOKEN=<docs-write-token> GITHUB_ACTOR=<actor> \
go run ./cmd/releasepair migrate \
  --release-id v0.1.0 \
  --formal-evidence formal-evidence.json \
  --docs-path docs/release.md \
  --local-platform linux/amd64 \
  --output migrate-summary.json
```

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
