# kosadm 操作指南

本页是安装、升级、卸载、救援与状态命令的完整操作说明和参数参考。首页只保留职责、前置和
一个安全的状态入口。

## 安装

```bash
kosadm install   --definitions <CRD 目录> --identity-database <控制面数据库> \
                 --control-plane-node <节点> \
                 --image <控制面镜像> --node-agent-image <节点代理镜像> \
                 [--kubeconfig <路径>]
kosadm bootstrap --definitions <CRD 目录> --identity-database <控制面数据库> \
                 --control-plane-node <节点> --nodes <数量> \
                 --image <控制面镜像> --node-agent-image <节点代理镜像> \
                 --provision-command <拉起运行内核并写出 kubeconfig 的命令>
```

`install --external` 走外置控制面形态：`--control-plane-kubeconfig` 指向运行控制面的集群，
`--kubeconfig` 指向被管集群；外置形态不在安装输出给一次性口令，只给
`POST /api/v1/bootstrap/owner` 的领取入口。

`--image` 与 `--node-agent-image` 省略时，安装计划填回默认引用
`ghcr.io/tsic404/kos-control-plane:v0.1.0` 与 `ghcr.io/tsic404/kos-node:v0.1.0`；默认引用在首个
正式配对登记并核对前不视为已验证或可拉取，正式控制面引用从
[正式配对说明](release.md#核对正式配对)取得。使用自有或私仓制品时必须显式给出这两个参数，三种
形态（已有集群、引导安装、外置控制面）都接受；没有可拉取的镜像时不要开始安装，也不要依赖默认值。

### 控制面数据库

`--identity-database` 是控制面实际服务的那个库：安装把首个 Owner 写进去，渲染出的控制面
用同一个绝对路径把它挂进工作负载（`-database`），所以安装输出打印的一次性口令就是 pod
里那个账号。该文件必须在控制面所在节点的文件系统上（与 `/var/lib/kosd/packages` 是同一
种交付模型），工作负载以该文件的属主身份运行；节点是容器时（例如 k3d）要把该目录映射进
节点，否则 pod 看不到安装写下的库。

### 控制面节点固定

`--control-plane-node` 是持有该文件的那个节点，安装会把控制面固定到它上面：这个库是
节点本地目录（hostPath），只读到 pod 所在节点的文件系统。控制面一旦落到别的节点，
它会新建空库，账号就登不上。

省略时只在一种情况下推断：在场的节点里恰有一台与执行安装的主机同名（比较口径见
ADM-C-70，去空白、转小写，短名与全限定名只比第一个点之前的部分）。零匹配或多匹配都
不会猜，安装会在写任何对象之前拒绝，并提示用 `--control-plane-node` 指定持有该库的
节点。引导安装按观察到的节点集合判断，多匹配立即拒绝；在 `--node-timeout` 内仍没有
唯一匹配则拒绝继续等待。所以即使只有一个节点，「不填」也不等于「工作负载不固定」：
能唯一匹配时会固定到它，匹配不上时直接失败。

外置形态下这个节点属于运行控制面的那个集群。安装给定时会核对这个节点确实存在，不存在
则在写任何对象之前拒绝；引导安装会在声明的节点等待时限内等它加入。升级只有在同时给出
`--identity-database` 时才接受该参数，并核对它等于命令实际运行的节点（见下）。固定按
节点名绑定，不依赖 hostname 标签。路径经过符号链接时按链接的真实目标投递；目标落在只读包
目录里会被拒绝。

纯平台升级不必重传库参数：省略 `--identity-database` 时沿用安装写在控制面 Deployment
上的投递，包括它的库路径与节点固定。只有节点维护升级（`--node`）要求它，且该文件必须是
命令所在节点上的那一份；显式给的节点只用于校验，不会当作文件来源。

### 窗口同源入口配置

正式部署在运行 `kosadm install`、`kosadm bootstrap` 或 `kosadm upgrade platform` 时通过环境变量
`KOSD_CONSOLE_ORIGIN` 给出控制台浏览器可序列化的 HTTPS origin（例如
`https://console.example`，不带路径、查询或通配符），安装器把它写进控制面 Deployment 的
`kos-control-plane` 容器，不新增 CLI 参数（`KOSD-C-137`）。未设置时既有入口照常服务，但新的
App 贡献不能激活；设置非空但格式非法时控制面拒绝启动并在错误中点名 `KOSD_CONSOLE_ORIGIN`。
升级未给出该变量时保留已被服务 Deployment 持有的值；要更改值须给出新值并重启控制面。

安装器在新装或首次迁移时创建控制面命名空间的 `ConfigMap/kosd-app-origins`（初始
`claims.json` 为 `{}`）与空的 `ConfigMap/kosd-window-routing`；升级不覆盖已存在的对象，
整机卸载在控制面停止后删除它们（`KOSD-C-115`）。获准部署身份按发行说明用 `kubectl patch`
写入 `kosd-window-routing` 的 `assetUpstream`、`assetUpstreamCA.pem`、`ingressClassName` 与
`ingressProfiles.json` 键；控制面对该对象只按名读取（`KOSD-C-130`）。

## 卸载

```bash
kosadm uninstall [--namespace <名称>] [--mode existing-cluster|bootstrap|external-control-plane] \
                 [--control-plane-kubeconfig <路径>] [--data retain]
```

`uninstall` 默认保留数据并输出六类遗留清单，同时移除控制面与节点代理及其身份与权限；
数据删除只能走卷路径（KOSD-C-04），命令不提供一键清空。

## 实例预览密钥

```bash
kosadm instance-preview-keys rotate <当前 active 密钥 ID> [--namespace <名称>]
kosadm instance-preview-keys retire <旧密钥 ID> [--namespace <名称>]
```

`install` 在控制面命名空间置备专用 Secret `kosd-instance-preview-keys`（`keyring.json`），
重跑、重启与升级保留同一安装的既有密钥环；`uninstall` 移除它。`rotate` 用 Secret UID 与版本
做条件更新，原子新增密钥、切换 `active`、把旧 ID 放入 `retiring` 并在读回后记录两处
最早退休时间（不早于读回时刻加 5 分钟及 4 秒时钟余量）；切换已落库但退休时间未补记时，
按原旧 ID 重送只补记并读回，不生成第二个密钥。`retire` 在到达最早退休时间后按当前版本
移除旧 ID；未到时间、为 `null` 或仍为 `active` 时拒绝，已删除的同一 ID 重送不改变环。
两条命令只输出密钥 ID、Secret UID/版本与时间，不输出密钥材料（KOSD-C-140）。

`retire` 的前置条件（KOSD-C-140）：先确认安装方与处理签发或确认的当前 `kosd` 进程的
UTC 时钟误差都不超过 1 秒，再执行退休；轮换期间若替换过进程，旧、新进程均须满足此约束。
无法确认这一前提时不得退休，命令本身无法检查部署时钟，操作者的本机时钟也不能替代这项
核对。

## 救援

```bash
kosadm rescue [--resource <group/version/resource | version/resource>]... [--namespace <名称>]
```

`rescue` 只读原生资源，不写对象、不启动调和。

## 状态

```bash
kosadm status [--namespace <名称>]
```

`status` 只读地报告安装命名空间、控制面副本、对象定义与组件就绪状态。`Namespace: … (installed)`
只表示安装命名空间存在；控制面是否就绪要看 `Control plane: <名称> N/N ready` 与组件行——
仅有命名空间或对象定义不等于控制面已就绪。

### 平台升级

```bash
# 纯平台升级：不传库参数，沿用安装写下的投递（库路径与节点固定）
kosadm upgrade platform  --definitions <CRD 目录> --image <仓库名>@sha256:<64位小写十六进制摘要> \
                         --node-agent-image <节点代理镜像> \
                         --installed-framework <版本>... \
                         --package <包引用>=<本地文件>...
```

`upgrade platform` 先替换对象定义、再替换控制面，并按 `pkg/install.Render` 重渲染节点代理
DaemonSet；`--image` 必须用摘要固定，它与 `--node-agent-image` 都必须指向实际可拉取的发行镜像。`--installed-framework`
与每个已安装组件对应的 `--package` 都是必需输入：替换对象定义前先判断这次发行是否移除仍有扩展
依赖的框架 API 版本，仍有依赖则整次升级不发起并列出依赖者；漏给某个已安装组件的包时同样不发起，
而不是把该扩展当作不依赖。

目标控制面镜像（`--image`）在同集群（含原引导安装）与外置形态（`--external`）都必填，没有 CLI 或
发行默认，也不从当前 Deployment、Pod 或 `imageID` 推断；既有 `DefaultImage` 只服务安装，不作为升级
默认。引用格式为 `<仓库名>@sha256:<64 位小写十六进制>`，可同时带合法标签但按摘要定位、渲染时保留
原引用。省略参数、单次空值、重复参数、语法非法（空白、空仓库名、多重 `@`、空摘要、算法非
`sha256`、摘要非 64 位小写十六进制）以及语法合法但无摘要（仅仓库名或仅标签）都在读取集群配置、
安装状态、批准文件与能力索引之前拒绝，也早于 `--shared-class-delete-approvals` 的检查；只报首个
失败，退出码 2，stderr 含对应稳定 code 与 `--image`：省略或空值为 `PlatformUpgradeImageRequired`，
重复或语法非法为 `PlatformUpgradeImageInvalid`，无摘要为 `PlatformUpgradeImageDigestRequired`。

升级计划和最终提交的 `Deployment/kos-control-plane` 模板中唯一 `name=kos-control-plane` 的容器即
该目标引用。同集群升级用这份目标模板的 digest 查询内嵌能力索引，当前 Deployment 的 digest 只用于
`status` 取证，不替代目标摘要；目标为 `unknown` 或明确 `unsupported` 时以
`SharedDeleteApprovalUnsupported` 拒绝且不写入，即使未传批准文件也不放行。外置形态固定目标镜像，
不运行同集群批准能力门禁，但仍拒绝非空共享类删除批准清单。

**旧调用迁移**：旧发行中省略 `--image`（或只给标签）的 `kosadm upgrade platform` 调用（含自动化
脚本）不再可用，因为旧标签默认值不再作为升级目标。升级前先从所选发行的发布记录（自建制品用其
构建或推送记录）核对控制面镜像仓库名与完整 manifest digest，再把每次调用补成
`--image <仓库名>@sha256:<摘要>`（完整摘要引用）；修正后仍按其余预检与能力判定执行。

### 节点维护升级

```bash
kosadm upgrade platform  --definitions <CRD 目录> --image <仓库名>@sha256:<64位小写十六进制摘要> \
                         --node-agent-image <节点代理镜像> \
                         --identity-database <控制面数据库> \
                         [--control-plane-node <节点>] \
                         --node <节点>... --version <目标版本> --downtime 15m \
                         --installed-framework <版本>... \
                         --package <包引用>=<本地文件>...
```

`--node` 可重复；`--downtime` 是单值（例如 `15m`），整次请求共用，不是每个节点一份。

给出 `--node` 时按节点维护流程预检、摘除、停止 node-local 应用并驱逐其余工作负载，节点报告
`--version` 后恢复。预检有不可判定项时整次升级不发起。

节点维护升级（带 `--node`）要给出 `--identity-database`：摘除与恢复的记录写进该库，升级
期间节点设置因此显示「计划维护」，恢复后该归属清除。该文件指的是命令所在节点上的那一份，
必须是已存在的普通文件（升级不建库，路径不存在即拒绝）；`--control-plane-node` 只用于核对，
给定时必须等于命令实际运行的节点。纯平台升级（不带 `--node`）不需要它：不传时沿用安装写在
控制面工作负载上的投递，把操作者引向本机同名副本反而会改动另一份库。

`--image` 必填且必须用 `@sha256:<64位小写 hex>` 摘要固定，以便升级前核对目标控制面的共享类删除
能力；省略、只给标签或引用格式错误都按上节的 `PlatformUpgradeImage*` code 在任何写入前拒绝。
`--node-agent-image` 省略时填回默认引用。
升级会替换控制面工作负载和节点代理 DaemonSet，不会沿用已安装的镜像。两个镜像都必须可拉取再
开始；使用自有或私仓制品时显式给出两个参数。没有可拉取镜像时不要开始升级。升级不会创建发行
制品。

### 扩展升级

```bash
kosadm upgrade extension --package <包引用>=<本地文件>... --target <组件>=<包引用>...
```

`upgrade extension` 以替换组件声明发起：先给出升级前后的贡献差异与检查问题，检查失败时拒绝
升级并列出原因，通过后写入替换声明并跑一次安装流程。

节点维护是升级的内部步骤，不另设子命令。

## 能力索引

```bash
kosadm capability-index --output json
```

只读写出 `kosadm` 内嵌能力索引的原始字节（不重排、不补换行、不重新序列化），不读取
kubeconfig、安装参数或网络。嵌入索引缺失或不能完整解析时非零退出，stderr 含
`CapabilityIndexUnavailable`，stdout 为空；退出码 0 时下载件的内嵌登记可按
[正式配对说明](release.md#核对正式配对)核对。外部同名索引文件或环境变量不会
改变导出或状态判定结果。
