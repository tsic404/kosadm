# 发行装配与最短部署

本页只覆盖**已有 k3s（含 k3d）集群上的首次安装**：从固定提交装配 `kosadm`、控制面镜像、
节点代理镜像与对象定义，按摘要安装并核对首装结果。平台升级、引导安装（`bootstrap`）、
外置控制面与浏览器侧的用户验证不在本页范围。

当前仓库不发布 release 制品，安装默认引用 `ghcr.io/tsic404/kos-control-plane:v0.1.0` 与
`ghcr.io/tsic404/kos-node:v0.1.0` 尚不可拉取；发布到公共仓库需要发布权限与发行决定。

## 一套发行输入

- `kosadm` 可执行文件（本仓）。
- 控制面镜像 `kosd` 的 `Dockerfile` 构建产物。
- 节点代理镜像 `kos-node` 的 `Dockerfile` 构建产物；每节点一个实例。
- 对象定义目录 `kosd/config/crd`（10 类内核对象定义；安装器读取其中的 `.yaml` 与 `.yml`）。

`hack/release.sh` 拒绝带未提交改动的检出，按名称顺序对 `config/crd` 下全部 `.yaml` 与
`.yml` 计算整体校验和，构建两个镜像与 `kosadm`，并在 `--push` 后绑定本次推送回执中的
manifest digest。可预检的本地失败（输出路径不可写、对象定义缺失或不可读、校验命令失败、
输出指向 CLI 自身、CLI 或镜像构建失败，以及推送前取得的字段）都发生在推送之前；清单先
写入同目录临时文件再原子改名，失败不会留下半份 JSON，已有清单保持不变。两次推送完成后
立即保留回执中解析出的摘要，之后的本地失败（清单写入、改名等）都走同一条报告路径，列出
已成功推送的引用与摘要、核对和重试方法；只有确实没有解析到唯一摘要时才报告未知。候选
`bin/kosadm` 先构建到 `bin/` 下的临时目录，与预发行清单一起在提交时事务性安装并备份旧
CLI 与旧清单；镜像构建、推送或清单写入失败不会覆盖已发布的 `bin/kosadm`，收到可捕获中断
（HUP/INT/TERM）或提交失败时恢复旧 CLI 与旧清单，恢复失败时保留备份目录并打印路径。用法：

```bash
hack/release.sh --version <tag> --registry <host[:port]> [--push-registry <host>] \
  [--kosd <dir>] [--node <dir>] [--output <file>] [--push]
hack/release.sh --finalize <pre-release.json> [--kosd <dir>] [--node <dir>] [--output <file>]
```

## 预发行清单与最终记录

登记能力索引会改动 `kosadm` 的源码，因此正式 CLI 不是预发行清单中 `commits.kosadm` 的
构建产物。两步分开记录：

1. **预发行清单**（`stage: "pre-release"`）：`hack/release.sh --version ... --registry ...
   --push` 构建并推送两个镜像，记录三仓提交、两个镜像的标签与摘要引用、对象定义校验和。
2. **最终记录**（`stage: "final"`）：把预发行清单中的控制面 digest 按实际能力登记进
   `pkg/install/capability_index.json`（含 `shared-class-delete-approvals/v1: true`）并提交后，
   运行 `hack/release.sh --finalize <预发行清单>`。脚本核对三仓干净、`kosd` 与 `kos-node`
   提交及对象定义校验和与预发行清单一致、控制面 digest 已在能力索引中登记为 `true`，从当前
   干净的 `kosadm` 提交重建 `bin/kosadm`，并原子写出最终记录：`commits.kosadm` 是最终 CLI
   的本地登记提交（默认不在远端引用上，见下），`cli.sha256` 是构建机生成的产物摘要，
   `images` 与 `definitions` 沿用同一对已推送镜像摘要与对象定义校验和，`preRelease` 指回
   预发行清单及其校验和。

`--finalize` 需要 `jq`，且不会重新构建或推送镜像。它会先校验输入自洽，再构建 CLI：

- 预发行清单与能力索引都必须是**恰好一份** UTF-8 JSON 文档（与 `kosadm` 使用
  `json.Unmarshal` 解析能力索引的口径一致）；拼接多份 JSON 会被拒绝。
- 两个镜像的 `ref`、`pinnedRef`、`digest` 必须指向同一仓库与同一发行输入：`ref` 为
  `<仓库>:<version>`，`pinnedRef` 为 `<仓库>@<digest>`（不允许标签 pin）；控制面仓库以
  `/kos-control-plane` 结尾、节点代理仓库以 `/kos-node` 结尾，且两者共享同一 registry 前缀。
- `--output` 与预发行清单、CLI 路径按物理路径比较：父目录别名和文件级符号链接都会解析到
  真实目标。只要输出会落到预发行清单原件（包括经文件符号链接读入的原件）或 `bin/kosadm`，
  就在构建前拒绝。

正式 CLI 先构建到 `bin/` 下的临时目录，最终清单也先写入输出目录的临时文件。两者都准备好后
才备份已有 `bin/kosadm` 与同路径旧清单，再原子安装 CLI 并发布最终记录。清单发布失败或安装
期间收到 HUP/INT/TERM 时，脚本恢复上一份 CLI 与旧清单（原本不存在时删除新产物），保留上一套
最终记录与 CLI 的校验和配对；若恢复失败，脚本不删除备份目录，并打印其中 CLI 与清单备份的
实际路径。最终 CLI 的校验和可按记录核对：

```bash
sha256sum kosadm/bin/kosadm
jq -r '.cli.sha256' "$work/release-v0.1.0-final.json"
```

最终记录中的 `commits.kosadm` 是执行登记时在当前 `kosadm` 检出上创建的**本地登记提交**
（在干净提交上追加对 `pkg/install/capability_index.json` 的登记修改），默认不推送到远端，
因此第三方不能按该 SHA 检出。`cli.sha256` 是构建机生成的 `bin/kosadm` 摘要，只用于核对
同一份产物；第三方用相同源码重建不保证得到相同摘要（Go 工具链版本、`-buildvcs` 等构建
环境信息都会影响结果）。发行输入中可独立核对的是镜像摘要与对象定义校验和：`images` 的
`pinnedRef` 直接绑定已推送镜像摘要，`pkg/install/capability_index.json` 应包含
`images.controlPlane.digest` 且值为 `true`；对象定义校验和可独立重算：

```bash
(cd kosd && find config/crd -mindepth 1 -maxdepth 1 ! -type d \
  \( -name '*.yaml' -o -name '*.yml' \) -print | LC_ALL=C sort | xargs sha256sum | sha256sum)
```

### 能力索引

`kosadm` 内嵌 `pkg/install/capability_index.json`，以控制面镜像 digest 标注能力
（ADM-C-71、ADM-C-72）。镜像未登记时 `kosadm status --output json` 会报告
`controllerSupport: unknown`、`state: invalid`，`kosadm upgrade platform` 也会拒绝它以该摘要
为目标。这不是首装不可用：安装、控制面就绪、健康检查与首个 Owner 登录都不依赖该登记；
但公共发行前必须登记控制面 digest 并重建 CLI。已登记且运行登记账本有效时，`status` 报告
`controllerSupport: supported`、`state: ready`。

## 从干净检出到摘要安装（k3d 实测路径）

以下路径已在 `k3d v5.9.0`、`k3s v1.35.5+k3s1`（1 server + 1 agent）上验证。所有临时文件
（kubeconfig、数据库目录、清单）都放在独立的 `$work` 下，不写入三个检出。以下代码块在同一
shell 会话中按顺序执行；`set -eu` 让创建和检查失败立即停线，`cleanup_release_test` 只清理
本次确认创建的资源。

```bash
set -eu
work=$(mktemp -d)
suffix="$(date +%s)-$$"
cluster="tsi5438-$suffix"
registry_name="tsi5438reg-$suffix.localhost"
port=5113
pf_pid=
created_cluster=0
created_registry=0

cleanup_release_test() {
  [ -z "$pf_pid" ] || kill "$pf_pid" 2>/dev/null || true
  if [ "$created_cluster" = 1 ]; then
    k3d cluster delete "$cluster" || true
    created_cluster=0
  fi
  if [ "$created_registry" = 1 ]; then
    k3d registry delete "$registry_name" || true
    created_registry=0
  fi
  rm -rf "$work"
}
trap cleanup_release_test EXIT HUP INT TERM
cd "$work"

# 1. 三个干净检出，固定到受测提交（替换为本次交付的完整 SHA）
git clone https://github.com/tsic404/kosd.git kosd
git clone https://github.com/tsic404/kos-node.git kos-node
git clone https://github.com/tsic404/kosadm.git kosadm
git -C kosd checkout <kosd-commit>
git -C kos-node checkout <kos-node-commit>
git -C kosadm checkout <kosadm-commit>

export KUBECONFIG="$work/kubeconfig"
```

创建本地 registry 前，先核对宿主 Docker 守护进程信任本次的明文 HTTP registry。k3d
registry 默认只提供 HTTP，而宿主 Docker 对非本地 registry 默认使用 HTTPS；未在
`insecure-registries` 中信任 `127.0.0.1:<端口>` 时，`hack/release.sh --push` 会在推送处
报 `server gave HTTP response to HTTPS client`。配置方式是在宿主 Docker 守护进程配置中
合并 `"insecure-registries": ["127.0.0.1:<端口>"]`（常见 Linux 为
`/etc/docker/daemon.json`，Docker Desktop 为 Settings → Docker Engine；保留原有条目，
不要整份覆盖），再重载或重启 Docker 守护进程（如 `sudo systemctl restart docker`）。若该
条目只为本次测试添加，测试结束并删除 registry 后应把它移除并再次重载/重启 Docker；原主机
已信任回环地址时无需改动。以下前置核对在创建 registry 之前执行：

```bash
docker_registry_config=$(docker info --format '{{json .RegistryConfig}}') || exit 1
if ! printf '%s\n' "$docker_registry_config" | jq -e --arg ep "127.0.0.1:$port" '
  ((.InsecureRegistryCIDRs // []) | index($ep)) != null or
  ((.IndexConfigs // {})[$ep].Secure == false) or
  ((.InsecureRegistryCIDRs // []) | index("127.0.0.0/8")) != null or
  ((.InsecureRegistryCIDRs // []) | index("127.0.0.1/32")) != null
' >/dev/null; then
  echo "Docker daemon does not trust 127.0.0.1:$port as an insecure registry" >&2
  echo "add 127.0.0.1:$port to insecure-registries and reload/restart Docker before creating the registry" >&2
  exit 1
fi
```

通过后，创建本地 registry 前再核对集群名、registry 名/容器名与端口；任一冲突即停线，不向
已有资源推送、安装或删除。宿主 Docker 推送用 `127.0.0.1:<端口>`，集群内节点拉取用
`k3d-<registry 名>:<端口>`；两者是同一个 registry 与同一份摘要：

```bash
clusters_json=$(k3d cluster list -o json) || exit 1
registries_json=$(k3d registry list -o json) || exit 1
containers=$(docker ps -a --format '{{.Names}}') || exit 1
listeners=$(ss -ltnH "sport = :$port") || exit 1
conflict=0
if [ "$(printf '%s\n' "$clusters_json" | jq -r --arg n "$cluster" '(. // []) | any(.[]; .name == $n)')" != false ]; then
  echo "cluster already exists or cannot be checked: $cluster" >&2
  conflict=1
fi
if [ "$(printf '%s\n' "$registries_json" | jq -r --arg n "k3d-$registry_name" '(. // []) | any(.[]; .name == $n)')" != false ]; then
  echo "registry already exists or cannot be checked: k3d-$registry_name" >&2
  conflict=1
fi
if printf '%s\n' "$containers" | grep -Fxq "k3d-$registry_name"; then
  echo "registry container already exists: k3d-$registry_name" >&2
  conflict=1
fi
if printf '%s\n' "$containers" | grep -q "^k3d-$cluster-"; then
  echo "cluster containers already exist: k3d-$cluster-*" >&2
  conflict=1
fi
if [ -n "$listeners" ]; then
  echo "port already in use: $port" >&2
  conflict=1
fi
[ "$conflict" = 0 ] || exit 1

k3d registry create "$registry_name" --port "$port"
created_registry=1
push_registry="127.0.0.1:$port"
pull_registry="k3d-$registry_name:$port"
```

装配预发行清单并推送两个镜像：

```bash
kosadm/hack/release.sh \
  --version v0.1.0 \
  --registry "$pull_registry" \
  --push-registry "$push_registry" \
  --kosd "$work/kosd" \
  --node "$work/kos-node" \
  --output "$work/release-v0.1.0.json" \
  --push

jq '{stage, commits, images, definitions}' "$work/release-v0.1.0.json"
```

把预发行清单中的控制面 digest 登记进能力索引，提交登记，然后生成最终记录与最终 CLI：

```bash
control_digest=$(jq -r '.images.controlPlane.digest' "$work/release-v0.1.0.json")
tmp=$(mktemp "$work/kosadm/pkg/install/.capability_index.XXXXXX")
jq --arg digest "$control_digest" \
  '. + [{"digest": $digest, "shared-class-delete-approvals/v1": true}]' \
  "$work/kosadm/pkg/install/capability_index.json" >"$tmp"
mv "$tmp" "$work/kosadm/pkg/install/capability_index.json"
git -C "$work/kosadm" add pkg/install/capability_index.json
git -C "$work/kosadm" commit -m "chore(release): register control-plane image capability"

kosadm/hack/release.sh \
  --finalize "$work/release-v0.1.0.json" \
  --kosd "$work/kosd" \
  --node "$work/kos-node" \
  --output "$work/release-v0.1.0-final.json"

jq '{stage, commits, cli, images, definitions, capabilityIndex}' "$work/release-v0.1.0-final.json"
sha256sum "$work/kosadm/bin/kosadm"
```

创建 k3d 集群。数据库目录与 kubeconfig 都在 `$work` 下；`--volume` 把同一绝对路径映射进
server 节点，因为 `--identity-database` 是节点本地文件，只映射到宿主时控制面容器看不到它。
离线环境拉不到默认 addon 镜像时可禁用不用的 addon（如下例的 `metrics-server`）；若核心
addon 尚未就绪，API discovery 可能残留不可用的 API 组（如 `metrics.k8s.io/v1beta1`），
安装前置快照会以 stale discovery 拒绝。完全离线时还需把核心 addon 镜像预载进节点
containerd，并确认 `kubectl -n kube-system get pods` 中的核心 addon 为 Running。

```bash
mkdir -p "$work/node-data"
k3d cluster create "$cluster" \
  --agents 1 \
  --registry-use "$pull_registry" \
  --volume "$work/node-data:$work/node-data@server:0" \
  --k3s-arg "--disable=metrics-server@server:*" \
  --wait
created_cluster=1
kubeconfig_text=$(k3d kubeconfig get "$cluster") || exit 1
printf '%s\n' "$kubeconfig_text" | sed 's#https://0.0.0.0:#https://127.0.0.1:#' > "$KUBECONFIG"

kubectl wait --for=condition=Ready nodes --all --timeout=180s
kubectl -n kube-system get pods
# 应没有不可用的聚合 API；有输出时先等 addon 就绪或禁用不用的 addon
kubectl get apiservices -o json |
  jq -r '.items[] | select(.status.conditions[]? | select(.type == "Available" and .status != "True")) | .metadata.name'
```

按最终清单中的摘要引用安装。`--control-plane-node` 必须填实际持有数据库文件的节点名：

```bash
kosadm/bin/kosadm install \
  --kubeconfig "$KUBECONFIG" \
  --definitions "$work/kosd/config/crd" \
  --identity-database "$work/node-data/kos.db" \
  --control-plane-node "k3d-$cluster-server-0" \
  --image "$(jq -r .images.controlPlane.pinnedRef "$work/release-v0.1.0-final.json")" \
  --node-agent-image "$(jq -r .images.nodeAgent.pinnedRef "$work/release-v0.1.0-final.json")"
```

安装输出包含首个 Owner 的一次性口令；不要把它写入文件、日志或仓库。安装后先核对状态、
控制面实际节点、逐节点代理、镜像摘要和健康，再继续改口令：

```bash
kosadm/bin/kosadm status --kubeconfig "$KUBECONFIG"
kosadm/bin/kosadm status --kubeconfig "$KUBECONFIG" --output json |
  jq '.installation.sharedClassDeleteApprovals'

kubectl -n kos-system get deployment kos-control-plane -o wide
kubectl -n kos-system get pods -o wide
kubectl -n kos-system get daemonset kos-node
kubectl get nodedevices -o wide
kubectl -n kos-system get pods -o json |
  jq -r '.items[] | select(.metadata.labels.app == "kos-control-plane" or .metadata.labels.app == "kos-node") | "\(.metadata.name) \(.spec.nodeName) \(.status.containerStatuses[0].imageID)"'
```

核对点：`status` 显示 `kos-control-plane 1/1 ready` 与 `Object definitions: 10`；控制面 Pod
只落在 `k3d-$cluster-server-0`；`DaemonSet/kos-node` 为 2/2，每个节点各有一个 Pod 并写入
各自的 `NodeDevice`；Pod 的 `imageID` 与最终清单中的两个摘要一致。
按上文登记控制面 digest 后，`sharedClassDeleteApprovals` 应为 `state: "ready"`、
`controllerSupport: "supported"`、`controllerImageDigest` 等于最终清单的控制面摘要。

健康检查：

```bash
pf_port=18080
pf_log="$work/port-forward.log"
listeners=$(ss -ltnH "sport = :$pf_port") || {
  echo "cannot check whether port $pf_port is free" >&2
  exit 1
}
if [ -n "$listeners" ]; then
  echo "port $pf_port is already in use; refusing to health-check an unknown service" >&2
  exit 1
fi

kubectl --kubeconfig "$KUBECONFIG" -n kos-system port-forward \
  --address 127.0.0.1 svc/kos-control-plane "$pf_port:8080" >"$pf_log" 2>&1 &
pf_pid=$!
pf_ready=0
for _ in 1 2 3 4 5 6 7 8 9 10; do
  if kill -0 "$pf_pid" 2>/dev/null &&
    grep -Fq "Forwarding from 127.0.0.1:$pf_port -> 8080" "$pf_log" 2>/dev/null; then
    pf_ready=1
    break
  fi
  kill -0 "$pf_pid" 2>/dev/null || break
  sleep 1
done
if [ "$pf_ready" != 1 ]; then
  echo "port-forward did not start on 127.0.0.1:$pf_port" >&2
  cat "$pf_log" >&2 || true
  exit 1
fi

health=
health_code=
for _ in 1 2 3 4 5 6 7 8 9 10; do
  kill -0 "$pf_pid" 2>/dev/null || break
  health_code=$(curl -sS -o "$work/health.json" -w '%{http_code}' \
    "http://127.0.0.1:$pf_port/api/v1/system/health" 2>/dev/null) || health_code=
  if [ "$health_code" = 200 ]; then
    health=$(cat "$work/health.json") || exit 1
    break
  fi
  sleep 1
done
if [ "$health_code" != 200 ]; then
  echo "control-plane health check failed (HTTP ${health_code:-none})" >&2
  cat "$pf_log" >&2 || true
  exit 1
fi
printf '%s\n' "$health" | jq -e '
  .status == "ok" and
  .state.readOnly == false and
  .protection.degraded == false
' >/dev/null || {
  echo "unexpected control-plane health response: $health" >&2
  exit 1
}
kill -0 "$pf_pid" 2>/dev/null || {
  echo "port-forward exited during the health check" >&2
  exit 1
}
printf '%s\n' "$health"
```

只有本次转发在本机成功绑定、日志确认监听的是 `127.0.0.1:18080 -> 8080`、进程仍存活且
200 响应满足 `status: "ok"`、`state.readOnly: false`、`protection.degraded: false` 时才继续。
端口已被占用、转发未启动或提前退出，以及响应不符合预期都会在读取 Owner 一次性口令前
停线并打印转发日志。

### 首个 Owner 登录与改口令（控制面 API 检查）

这一步是控制面 API 的首装检查，不是设计 `README-TC-2` 中浏览器侧的用户验证。改口令请求
必须带上本次登录响应中的 `token`（`Authorization: Bearer <token>`），否则控制面返回未认证。
口令与 token 只保留在当前 shell 变量中，不写入文件、日志或仓库。

```bash
read -r -s -p "one-time password: " ONCE_PW; echo
read -r -s -p "new password: " NEW_PW; echo

login_body=$(jq -cn --arg u owner --arg p "$ONCE_PW" '{username: $u, password: $p}')
login_response=$(curl -sS -w '\n%{http_code}' \
  -X POST http://127.0.0.1:18080/api/v1/auth/login \
  -H 'Content-Type: application/json' --data "$login_body")
login_code=$(printf '%s\n' "$login_response" | tail -n 1)
login_json=$(printf '%s\n' "$login_response" | sed '$d')
[ "$login_code" = 200 ]
printf '%s\n' "$login_json" | jq '{username, role, mustChangePassword}'   # true
token=$(printf '%s\n' "$login_json" | jq -r .token)

change_body=$(jq -cn --arg c "$ONCE_PW" --arg n "$NEW_PW" '{currentPassword: $c, newPassword: $n}')
change_code=$(curl -sS -o /dev/null -w '%{http_code}' \
  -X PUT http://127.0.0.1:18080/api/v1/auth/password \
  -H "Authorization: Bearer $token" \
  -H 'Content-Type: application/json' --data "$change_body")
[ "$change_code" = 204 ]

# 改口令后当前会话的 mustChangePassword 应为 false
curl -sS http://127.0.0.1:18080/api/v1/auth/session \
  -H "Authorization: Bearer $token" | jq '{username, role, mustChangePassword}'

# 旧口令 401，新口令 200
old_body=$(jq -cn --arg u owner --arg p "$ONCE_PW" '{username: $u, password: $p}')
new_body=$(jq -cn --arg u owner --arg p "$NEW_PW" '{username: $u, password: $p}')
curl -sS -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:18080/api/v1/auth/login \
  -H 'Content-Type: application/json' --data "$old_body"   # 401
curl -sS -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:18080/api/v1/auth/login \
  -H 'Content-Type: application/json' --data "$new_body"   # 200

unset ONCE_PW NEW_PW token login_body login_response login_json change_body old_body new_body
kill "$pf_pid" 2>/dev/null || true
pf_pid=
```

清理本次测试资源（只删除本次创建的集群与 registry；中途失败时由 `trap` 按
`created_cluster` / `created_registry` 标志清理）：

```bash
trap - EXIT HUP INT TERM
cleanup_release_test
```

## 当前阻塞

- 公共制品仓库尚无 `kos-control-plane`、`kos-node` 与 `kosadm` 的发行记录；匿名拉取默认引用
  失败。发布需要公共 registry 的写入权限与发行决定。
- 控制面镜像 digest 未登记进 `capability_index.json` 时，`status` 的共享类删除批准状态为
  `invalid`、`controllerSupport` 为 `unknown`，平台升级拒绝该目标；这是发布装配必须包含的
  步骤，不影响首装可用性。
