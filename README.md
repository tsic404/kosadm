# kosadm

KOS 平台项目：管理 CLI — 安装、引导、升级、卸载、救援、状态。

- 设计：`tsic/kos-design` 仓的 `kosadm/`（范围、契约、验收、决策记录）。

## 职责与安全边界

- `install` 与 `bootstrap` 在已有集群或引导出的集群上安装；`install --external` 把控制面放在
  另一个集群。三种形态都由同一条安装流程交付对象定义、权限、控制面工作负载与首个 Owner。
- `upgrade platform` 先替换对象定义、再替换控制面；`upgrade extension` 以替换组件声明发起。
  预检有不可判定项、漏给已安装组件的包、或发行移除了仍有扩展依赖的框架 API 版本时，整次升级
  不发起并列出原因。`upgrade platform` 的 `--image` 在同集群与外置形态都必填，须给出所选发行
  控制面镜像的完整 `@sha256:<64 位小写十六进制>` 摘要引用，省略会被拒绝；旧调用迁移步骤见
  [平台升级](docs/operations.md#平台升级)。
- `uninstall` 默认保留数据并输出六类遗留清单；数据删除只能走卷路径（KOSD-C-04），命令不提供
  一键清空。
- `rescue` 只读原生资源，不写对象、不启动调和；`status` 只读报告安装命名空间、控制面副本、
  对象定义与组件就绪状态。
- 控制面数据库是节点本地文件，安装把控制面固定到持有该文件的节点；落到别的节点会新建空库，
  首个 Owner 因此无法登录。

## 取得与前置

源码构建：

```bash
go build -o kosadm ./cmd/kosadm
```

本仓没有 release 制品；安装需要实际可拉取的控制面与节点代理镜像，默认引用
`ghcr.io/tsic404/kos-control-plane:v0.1.0` 与 `ghcr.io/tsic404/kos-node:v0.1.0` 需由发布方提供。
尚未发布时，可用[发行装配](docs/release.md)从固定提交构建并推送一套可核对的镜像与对象定义，
安装时用 `--image` 与 `--node-agent-image` 指向其摘要引用。

安装需要：

- 一个可用的 Kubernetes 集群与 kubeconfig。
- 发行版的对象定义清单（kosd 仓的 `config/crd`），由 `--definitions` 指向。
- 控制面节点上的控制面数据库路径（`--identity-database`）；该节点须已存在，安装会把控制面
  固定到它上面。
- 控制面镜像（`--image`）与节点代理镜像（`--node-agent-image`，未给时用默认引用）。

`status` 只需要 kubeconfig 与集群读取权限，不要求控制面已安装。

## 最小安全操作：状态

只读、可重复执行，不写对象：

```bash
./kosadm status --kubeconfig ~/.kube/config
# Namespace: kos-system (absent)
# Control plane: kos-control-plane absent
# Object definitions: 10
# Components: none
```

上面的输出来自已装 kosd 对象定义、尚未安装控制面的集群：`Object definitions: 10` 是集群服务的
内核对象定义数；`installed` 与 `absent` 按安装命名空间是否存在判定，`absent` 时其余字段仍会
列出已存在的定义与组件。若集群未装对象定义，该行为 `0`。`installed` 只因安装命名空间存在，
不等于控制面就绪；是否就绪看 `Control plane: kos-control-plane N/N ready` 与组件行。

## 命令一览

| 命令 | 用途 | 权威说明 |
|---|---|---|
| `kosadm install` | 安装到已有集群 | [安装](docs/operations.md#安装) |
| `kosadm bootstrap` | 在裸机上引导集群后安装 | [安装](docs/operations.md#安装) |
| `kosadm upgrade platform` | 替换对象定义与控制面；带 `--node` 时走节点维护 | [平台升级](docs/operations.md#平台升级)、[节点维护升级](docs/operations.md#节点维护升级) |
| `kosadm upgrade extension` | 以替换组件声明升级扩展 | [扩展升级](docs/operations.md#扩展升级) |
| `kosadm uninstall` | 移除安装并输出遗留清单 | [卸载](docs/operations.md#卸载) |
| `kosadm rescue` | 只读检查原生资源 | [救援](docs/operations.md#救援) |
| `kosadm status` | 只读报告安装与组件状态 | [状态](docs/operations.md#状态) |

## 文档导航

| 需要 | 读 |
|---|---|
| 完整参数、安装形态、数据库与节点固定、升级与卸载流程 | [docs/operations.md](docs/operations.md) |
| 从固定提交装配镜像与对象定义、最短部署 | [docs/release.md](docs/release.md) |
| 构建、单测、覆盖率与集成测试 | [docs/development.md](docs/development.md) |

## 构建与测试

命令与覆盖率口径见[开发页](docs/development.md#构建与测试)。

## 命令

完整参数与生命周期说明见[操作指南](docs/operations.md)。
