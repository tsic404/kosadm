# kosadm 开发与测试

本页覆盖构建、单元测试、覆盖率与集成测试入口。安装与生命周期参数见[操作指南](operations.md)。

## 构建与测试

```bash
make build        # go build ./...
make lint         # gofmt 检查 + go vet
make test         # 不需要控制平面的单元测试
make coverage     # 同一批单元测试 + Go 生产代码语句覆盖率门禁（pkg/cmd，排除测试与集成源码；≥80%）
make integration  # 需要真实 API server 的用例（tests/integration/，不计入覆盖率）
```

`make coverage` 调用 `hack/coverage.sh`：分母是 `pkg/...` 与 `cmd/...` 的受版本控制源码
（`_test.go` 与两个仅含包文档的 `doc.go` 除外），脚本还核对 profile 的文件集合与源码集合
一致，避免漏测文件静默缩小分母；比例按精确语句数比较，低于 80% 即失败。

`make integration` 会按 `Makefile` 里固定的 envtest 版本下载 kube-apiserver 与 etcd；
对象定义由 kosd 模块提供，kosadm 不保留第二份副本。每个用例自带 API server，因此集成目标
用 `-p 1` 串行执行，避免并行启动多个控制面耗尽主机资源。

## 发行配对工具

`pkg/releasepair` 维护固定 CLI—控制面配对的文档解析、OCI 裸 blob 制品、平台推导、索引构建、
正式核对与 `github.com/tsic404/kos` `refs/heads/release-pairs` 非强制快进登记；`cmd/releasepair`
是维护者使用的命令行入口
（`publish` / `promote`），使用方式见[正式配对](release.md#发布与登记)。它的单测使用进程内
OCI registry、内存 forge 与真实 `-overlay` 构建，随 `make test` 与 `make coverage` 一起执行。
