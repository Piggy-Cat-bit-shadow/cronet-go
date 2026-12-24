# cronet-go

> **这是 JiejieBox 使用的自定义 Cronet fork，也是唯一的源码维护和依赖入口。**
> 原有自定义改动保留；v154-patch5 是在原有源码上追加的维护补丁。

## 仓库与分支

| 位置 | 用途 |
| --- | --- |
| 本仓库 `main` | 开发源码、Go 绑定、自定义拨号与构建脚本 |
| 本仓库 `go` | 已发布的 Go 模块和原生库；供消费方锁定版本，不用于日常开发 |
| [naiveproxy](https://github.com/Piggy-Cat-bit-shadow/naiveproxy) 子模块 | 定制的 Chromium/Cronet 源码；具体提交以本仓库的 gitlink 为准 |
| [cronet-go-build](https://github.com/Piggy-Cat-bit-shadow/cronet-go-build) | 历史 CI 辅助镜像；已停用并归档为只读，不再构建或发布 |

**GitHub Actions 已于 2026-11-05 手动启用并确认能启动任务；日常构建统一在[本仓 Actions](https://github.com/Piggy-Cat-bit-shadow/cronet-go/actions)运行。**

**消费方应引用本仓库，不要引用 `cronet-go-build`。** 模块声明仍沿用
`github.com/sagernet/cronet-go`，消费方用精确的 `replace` 指向本 fork；
`lib` 子模块需要逐个列出，Go 不支持 `lib/*` 通配符替换。

清理记录：`cronet-go-build`（CI 镜像）与 `actions-probe`（排障仓）均已归档为只读，不再参与构建或发布；
删除动作待具备 `delete_repo` 权限后执行。两者不含本仓库之外的源码，归档前已保存完整 refs 与排障工作流原文。

当前维护 Chromium `154.0.8037.49`，已适配 NaiveProxy `v154.0.8037.49-5`
的证书封锁与 QUIC 补丁。原生库此次更新覆盖 Linux/amd64、Windows/amd64、
Android/arm64、macOS/arm64、iOS/arm64；其他架构的模块存在不代表本次已重建。

历史 native 分支保存在 naiveproxy 仓库的 `archive/2026-11-05/*` 标签中，
活动分支为 `cronet-go-dev-v154-patch5`。临时 CI 仓库不改变本仓库的自定义 fork 身份。

## 发布代次与消费身份

"pin 了 cronet-go" 要回答四个不同的问题，四层各自取证，不能互相替代。以 JiejieBox `v0.1.61` 实际使用的
代次为例（2026-12-14 本仓核对）：

| 层 | 回答的问题 | 本代次的事实 |
| --- | --- | --- |
| 1 源码 | 原生库从哪份 `naiveproxy` 源码编出来 | `naiveproxy` gitlink `0ca66a00765564593eb4d2e6d061fe950ac7cce2` |
| 2 原生构建 | 哪次构建产出了这些字节 | `go` 分支 `0a08bed`（"Build from `4d7e0c54`"） |
| 3 `go` 发布 | 哪些模块版本指向这些字节 | `go` 分支 `9560131`（"Generate all package for v0.0.1-143.0.7499.109-2.0.20261202054147-0a08bed931b8"） |
| 4 内核消费 | JiejieBox 实际 pin 了哪一代 | JiejieBox 的 `github.com/sagernet/cronet-go*` 共 31 条 `replace` 指向本仓，`release/source-lock.json` 记 `956013155a1e` |

`main` 上的源码会继续前进：本表核对的同一天，`main` 已在 `a771c231` 之后又有两个 CI 提交，`naiveproxy` gitlink 也
更新为 `8040f652…`。那是**未消费的候选线**，不代表 `go` 已发布；换到它必须重跑受控构建并重生记录（见下一节）。

### 一次生成，多次复用

```
main（源码 / CI 改动）
  └─ 受控原生构建 ──► go 分支  "Build from <main sha>"        （例：0a08bed）
                        └─ 生成模块树 ──► go 分支  "Generate all package for v<…>"  （例：9560131）
                                            └─ 伪版本被 JiejieBox pin 住
                                                └─ 内核 go.mod 的 31 条 replace 消费
```

上游 `go` 分支相对 `main` **独有两条提交**，就是"构建"和"生成"这两步（当前为 `05d39c3f`、`3c63a22`）。
它们不是待合并的源码改动，而是发布动作的产物——**不要为了"把 `go` 合进 `main`"重写历史**。`main` 领先 `go`
也是正常的：发布会以某个源码提交为基准，之后源码继续前进。

## 何时必须重建

**pin 变了不等于要重跑生成链。** 先做三步：

1. `go list -mod=readonly -m github.com/sagernet/cronet-go/...` 能解析到目标伪版本；
2. 目标平台的 `lib/*` 归档齐备（模块缓存里的 `libcronet.a` / `libcronet.dll`）；
3. 归档的 `size + sha256` 与 JiejieBox 仓的 `release/cronet-provenance*.txt` 一致。

三条都成立 → **直接复用**。只有「源码（第 1 层）需要变化」或「必交平台没有兼容制品」时才重评重建，并按
JiejieBox 的 `RELEASE-WINDOWS.md` §1 受控流程（`cronet_native.policy = controlled`）执行。

字节级账本与源码修订记录在 JiejieBox 仓：`release/cronet-provenance.txt`（Apple 五个归档）、
`release/cronet-provenance-{linux,windows,android}.txt`（其余平台）、`release/cronet-source-revisions.txt`
（gitlink 来源，仅描述、不进 gate）。

### 仅 Go 源码更新（不重建 native）

如果新 `main` 只改 Go 源码、没有改 native 输入或 native 字节，可以复用上一代已经验收的五个
受控 artifact，只发布新的 root Go 版本。手动 dispatch `Build` 时显式选择
`profile=jiejiebox`、`publish=true`、非空 `reuse_run_id`，并额外设置 `go_only=true`
（`cmd/build-naive publish --go-only`）。普通发布路径仍要求五个 native payload 都真实变化，
拒绝只改 metadata/版本常量的制品；`go_only` 是单独的、需证明的窄路径：

- native 输入使用 `native-identity` 的唯一权威清单：`naiveproxy` gitlink、build-naive 实际编译的全部非测试 Go 文件、根 `go.mod`/`go.sum`（构建器依赖）；workflow recipe 覆盖整个 preamble（事件、dispatch input schema/defaults、top env 等）、生成矩阵的 `plan` job 和五个 producer job。源码、recipe 必须与上一 published `go` 树相同；矩阵或构建器依赖变化会失效缓存并拒绝错误复用；
- 生产 job 把实际观察到的 runner/Go/ninja/ccache/sccache/SDK 环境和真实 Chromium clang/gn 版本写入缓存输出内的 toolchain 记录，并把**完整观察值（含版本文本）嵌入**每个 artifact 的 `lib/<target>/native-input-identity.json`；publisher 从这些明文值重算 runtime/toolchain 摘要，缺失或篡改拒绝，不是只信摘要。记录还包含 repository、run id/attempt、producer commit、workflow ref/path、head branch、ref/event/job；publish 前由只读 GitHub API 拉取选中 run 的该 attempt、workflow 元数据、分页完整 jobs（含 steps/status/conclusion）。当前 run 的工件允许 run 仍为 `in_progress`（不形成要求自身 workflow 已完成的循环）；历史 `reuse_run_id` 必须整个 run `completed/success`，并校验五目标对应 job 成功完成；
- 非发布目标的记录校验由仓库 `allTargets` 及 Linux musl/openwrt 变体动态派生，覆盖 main/full 的 Linux 各架构、Android、Windows、Darwin、iOS/tvOS 与 simulator；发布仍只接受 `controlledPublishTargets` 的五个 JiejieBox 目标，未知目标记录拒绝；
- 五个受控 artifact 的 native payload 必须与上一 `go` 树的对应字节完全相同；发布前按 manifest 的 SHA-256/大小逐个核对，manifest 仍由当前 `main` 的已下载 artifact 验证；
- `go` 树的 `lib`、`include`、`include_cgo.go`、`all` 全部沿用上一发布树；不覆盖重新打包产生的 metadata，不修改任何 lib 模块的 `go.mod` 或其已有版本；
- 只生成新的 root module（及引用新 root、沿用旧 lib 版本的 `all` 模块）版本。任何 native 输入或 payload 变化、任何 lib/include 变更都会拒绝该模式，应走普通发布/重建。
- go-only 的新 commit 以 `main` 为 parent，不继承旧 `go` tip，而新生成的 `all/go.mod` 仍会引用上一代 lib 的 pseudo-version commit（以及本次 first commit）；因此 go-only 和普通发布一样必须保留上一 published tip 的可达性。发布器统一解析 `archive/<branch>-previous-<expectedPreviousTip[:12]>`：不存在时把该 tag 与 `go` 更新放进同一次 `--atomic` lease push；已存在且指向同一 old tip 时只复用（不再创建）；指向其他 commit 则在 staging 前 fail closed。这样即使最终 writer 随后删除 staging ref，旧 tip 及其内的第一笔 pseudo-version commit 仍可从 remote tag 到达，不会因新历史/清理而丢失。
- `publish=true,go_only=true` 也先运行同一候选的五个真实 Go link/ABI 检查（Android arm64/amd64、Windows purego、Darwin arm64、iOS arm64），每个目标成功后才生成 `candidate_sha256` 回执；该候选摘要绑定完整当前源码提交、source/recipe digest 及上一 `go` 保留的整个 `lib/include/include_cgo.go/all` 树（headers、生成 binding、模块元数据），不再只取二进制哈希。只有独立的最终 writer job 校对五份回执与同一候选完全一致后才允许更新 `go`。缺少任一目标/任一失败/旧候选回执均在写入任何 ref 前拒绝。

非发布验证用显式 `validate_only=true`：必须同时有 `go_only=true`、`publish=false`、`profile=jiejiebox` 和
非空 `reuse_run_id`。它走同一 preflight、候选回执和五个 Go link 检查，但不运行最终 writer，不提交、打 tag 或 push；不要用它替代真实发布授权。

### 显式原生变化集刷新（普通 native refresh 的新世代路径）

普通 native refresh（`publish=true` 且 `seed_upgrade=false`、`go_only=false`、`validate_only=false`）默认行为不变：
没有声明时，五个受控 native payload 必须全部与已发布 `go` 树逐字节不同。工具链/SDK 变化真实地只改变部分平台时
（例如本次 Mac 的 Xcode 27 使 `darwin_arm64`、`ios_arm64` 改变，而 Android×2 与 Windows 字节不变），
可由受信 `workflow_dispatch` 的 `native_change_targets`（CLI `publish --native-change-targets`）显式声明精确变化集：

- 值是以逗号分隔的受控目录名，只接受 `android_amd64`、`android_arm64`、`darwin_arm64`、`ios_arm64`、`windows_amd64` 的非空子集；逗号周边空白忽略，解析后按名称规范化排序。重复、空项、仅空白、未知名称均拒绝。默认空值/未传等价于旧全量规则，不是“零变化”授权；显式集合没有 Darwin/iOS 特例，未来任何合法受控子集都走同一规则。
- 声明集合内每个目标的实际新 payload（`libcronet.a` / `libcronet.dll`）必须与上一 published `go` 字节不同；集合外每个受控目标必须逐字节相同。声明了却没变、没声明却变化都拒绝；实际变化集合必须与声明集合精确相等。
- 即使部分 payload 字节相同，仍必须有当前 run 同一 attempt 的五目标真实生产证据：五个 producer job 成功、对应 `Build` step `completed/success`（缓存命中导致 `Build` skipped 不接受）、五份当前 run 的新 identity 记录与完整 artifact manifest/哈希检查。仍复制五个完整新打包的 lib 目录；原有产物架构/文件完整性检查、producer 测试、公共头文件与生成的 Go binding 内容，以及 exact-five module version mapping 校验均保留。五个受控 lib 模块因携带新 identity/元数据均获得新 pseudo-version，其余 24 个 lib 沿用旧版本。未声明目标的 native payload 字节不变，不代表其 lib 模块版本不变。
- 该声明仅用于普通 fresh native refresh：要求 `profile=jiejiebox`、无 `reuse_run_id`，与 `seed_upgrade`、`go_only`、`validate_only` 互斥；现有 `seed_upgrade` 仍只接受五个全同，未声明的普通发布仍要求五个全变，`go_only` 及其只读 `validate_only` 规则不变且不能携带该声明。历史复用/混 attempt 的证据不能用于该路径。
- 显式声明与 `seed_upgrade` 一样禁用整包构建缓存：五个 producer（Linux、Darwin、Windows、Android、Linux musl）的 `actions/cache@v4`（`id: build-cache`，路径 `naiveproxy/src/out`）只在 `native_change_targets == ''` 且非 seed 时运行。已有缓存不会让 dry-run 或同 SHA 正式发布的 `Build` 变成 skipped；toolchain 缓存与 ccache/sccache 编译加速缓存保留。
- iOS producer 在 `get-clang`/GN/ninja 之前对 pin 住的 `naiveproxy/src/base/features.cc` 应用一个确定、幂等的构建期源码修正：只把 Kqueue 头文件与 `MessagePumpKqueue::InitializeFeatures()` 调用的两个 `#if !BUILDFLAG(IS_IOS) || !BUILDFLAG(USE_BLINK)` guard 收窄为 `#if !BUILDFLAG(IS_IOS)`。原因是该源码以 `is_cronet_build=true` 构建 iOS 时，`base/BUILD.gn` 选择 `message_pump_io_ios.cc` 并排除 `message_pump_kqueue.cc`，而 `USE_BLINK=false` 使旧 guard 仍调用不存在于归档的定义；这不是可通过链接参数或弱化未定义符号门禁解决的问题。源文件不是已知的完整两处 block、只改了一处或出现额外 guard 时构建直接失败且不写入；非 iOS 目标不改文件。修正逻辑属于实际编译的 builder Go 源码，自动进入 native source identity，改变修正即改变摘要并使旧构建缓存失效。
- 显式声明的正式发布拆成同候选的两阶段链路：`publish` job 只做非写远端 preflight、物化候选并产出绑定候选摘要的 identity receipt；随后 Ubuntu 对 Android×2、Windows purego，Apple runner 对 Darwin arm64、iOS arm64 逐一做消费者级 Go link/ABI 检查并上传报告。iOS arm64 在生成 archive **之前**先解析 `xcrun --sdk iphoneos --show-sdk-path` 与 `xcrun --sdk iphoneos -f clang`，导出同一套设备工具链环境：`SDKROOT=<sdk>`、`CC=<iphoneos clang>`（按 Go 参数规则单引号引用完整路径，兼容 `Xcode 27.app` 等含空格路径）、`CGO_CFLAGS/CGO_CPPFLAGS/CGO_CXXFLAGS/CGO_LDFLAGS='-target arm64-apple-ios15.0 -miphoneos-version-min=15.0 -isysroot "<sdk>"'`；然后 `go build -buildmode=c-archive` 生成 cgo 对象（不是默认 macOS CC 的对象）。生成的 `go.mod` 通过两条 `go mod edit "-replace=<module>=<candidate path>"` argv 写入，由 Go 正确引用含空格候选路径。最后再由同一个 iphoneos clang/target/SDK 把调用导出 Go wrapper（`e07CronetLinkProbe` → `cronet.NewEngine()`/`Destroy()`，依赖 Cronet 原生 C API 符号）的最小 C 消费者与生成的 archive、候选 `libcronet.a` 及 `go list` 输出的 cgo linker argv 做**最终 executable 链接**（追加 `-lobjc -lc++ -Wl,-undefined,error`）。`CgoLDFLAGS` 已逐元素是 argv，脚本原样保留每个元素，不再二次 `shlex.split`，含空格路径不会被拆坏。只有最终链接成功才写 `status=linked` 报告；未解析原生符号会失败且脚本先删除旧报告。`publish-go-only` 这个最终 writer job 只有在 `publish` 和 Apple validation 都成功、五份 `status=linked` 报告都匹配实际 staged candidate 时才运行。发布器会从临时候选树重新计算候选摘要并核验全部报告；缺少/失败/其他候选的报告在 commit、staging ref、archive tag 或 `go` 写入前拒绝。该路径检查的是本次同一 run、同一批五个制品（非仅架构检查，也不依赖 go-only 后验）。
- 比较基线固定为已核对的旧 `go` 完整 commit SHA，不再对可变引用名做后续字节比较。旧树和新 staged 树里的受保护路径必须全部是 ordinary regular file：用 Git tree/index mode 拒绝 `120000` symlink 和 gitlink；copy 也拒绝源 symlink/特殊文件。artifact manifest 文件集合必须恰为生成器产物清单（含五目标生成的 Go binding），五目标共享 headers 与 `include_cgo.go` 的哈希必须一致。实际 staged Git index 中每个受控目标目录的文件清单必须精确匹配，每个 shared header/binding、generated binding、identity、go.mod 和 payload 的 blob 必须与已校验 manifest 的 SHA-256/大小一致；缺失、旧目录残留文件、额外文件或 link 都拒绝。此 staged-tree 检查适用于所有非 go-only 原生发布。
- 审计记录持久写入 `all/native-generation.json`（`schema_version: 1`）。字段：`mode`（`declared-native-change-set` / `full-native-refresh` / `legacy-seed-upgrade`）、`source_commit`、`previous_go_commit`、`producer_run_id`、`producer_run_attempt`、规范化 `declared_native_change_targets`、`byte_identical_native_targets`、以及逐目标 `native_payloads`（`target`、`path`、`bytes`、`sha256`、`previous_bytes`、`previous_sha256`、`changed`）。显式发布的 commit message 与日志也记录已验证变化集和保留不变的 payload。`go_only` 不重写该文件；它恢复并保留整个 `all` 树，因此后续 root-only Go 发布继续携带最近一次原生世代 receipt。失败/被拒的发布不会留下 receipt 或修改 refs。
- 只读预览用 `dry_run=true`（仅手动，`publish=false`）配合非空 `native_change_targets`：禁用整包缓存，跑同一 manifest、identity/API 证据、新旧字节验证及同一五目标 link 检查，在临时本地 worktree 中打印 receipt JSON，但不提交到任何分支、不创建 staging/tag ref、不 push，也不改远端 `go`。它要求 `profile=jiejiebox`、无 `reuse_run_id`、非 `seed_upgrade`/`go_only`/`validate_only`，且不能与 `publish=true` 同时使用。**跨 job 冻结候选**：Ubuntu preflight 上传 `e07-native-refresh-candidate-identity` artifact（内含 `previous_go_commit` 与 `candidate_sha256`）；Apple job 读取该冻结旧 SHA，要求当前远端 `go` tip 仍等于它，之后只用该旧 SHA 物化候选，并把实际 candidate digest 与 Ubuntu 冻结值比较，不等即拒绝做 link。Apple 上传自己两份报告后下载 Ubuntu 报告，将五份汇总调用 `publish --dry-run --link-report-dir` 按同一实际 staged 树重新核验；因此 dry-run 必须五报告一致才整体 success，不能把 tip 漂移前后的两套报告分别成功相加。正式 writer 仍独立重算五报告。dry-run 的 workflow 仍做本地 `git fetch` 更新 runner 上 `refs/remotes/origin/*` 元数据；publish preflight、Apple validation 与最终 writer 三处都用显式 `+refs/heads/${TARGET_BRANCH}:refs/remotes/origin/${TARGET_BRANCH}` refspec 强制刷新且仅刷新该本地 remote-tracking ref（self-hosted checkout 跨 run 保留旧 tip 时也能前移到新快照；远端仍只读，不 prune/删除其他 ref，也没有任何 push），后续仍按实际解析的该 tip 做 previous/tip 校验。
- 失败路径不再在创建 staging ref 后调用 `os.Exit/log.Fatal`：发布主体和后续 helper 均返回 error，`publish-staging-*` 的删除在 defer 中执行（短暂网络失败会重试），因此验证、模块生成、commit 或最终 push 失败后仍会清理。旧 `archive/<branch>-previous-*` tag 不再由 workflow 提前推送；Go 发布器在全部验证和 link receipts 通过后，将 archive tag（若尚不存在）与 `go` 更新放进**同一次 `--atomic` lease push**，lease 竞争或任何一方失败都不会产生新 archive tag 或移动 `go`。若该原子 push 已成功、仅随后 staging ref 删除重试耗尽，CLI 会以成功状态退出并清晰打印 `status=published_with_cleanup_pending`、`published_commit=<SHA>`、`pending_staging_ref=refs/heads/<分支>`（同时写入 `GITHUB_STEP_SUMMARY`），警告不要将已发布运行当成失败重试；只有已确认更新前/触发失败才返回 fatal，并在错误中同时列出待清理 ref。真实发布仍保留 previous-tip 重读、最终 mapping/version validation 和 force-with-lease single-writer 保护。

- retained candidate 的重试安全只依靠路径隔离：`publish` 与 `validate-go-only-apple` 的所有 `--candidate-dir`、candidate identity、Ubuntu/Apple link 和 identity 下载/上传环境变量统一使用同一 run+attempt 唯一路径 `${RUNNER_TEMP}/e07-candidate-${GITHUB_RUN_ID}-${GITHUB_RUN_ATTEMPT}`（identity 为同前缀加 `-identity.json`；跨 job 的 preflight identity basename 同步匹配）。成功 dry-run / validate-only 的 worktree 保留到后续真实 link 使用；非 retained 的临时 publish/validate worktree 也使用每个调用唯一的 `os.MkdirTemp` 路径。两者都**不执行显式文件清理**，留给 OS / GitHub runner 的 `RUNNER_TEMP` / 临时目录处置；persistent runner 可能因此逐步积累 bounded 的 stale `.git/worktrees` 元数据，但下次 run/attempt 使用全新路径，永不重用旧注册，因此不会阻塞重试。workflow 与 Go publisher/验证器均不含 candidate 的 `git worktree remove --force`、`git worktree prune`、`git worktree add -f` 或递归 `os.RemoveAll`，也不做 marker/ownership 推断或 stale recovery；放弃清理优先保证不会删除未知/其他分支工作及未提交文件。该策略只改变候选 worktree 的位置/处置，不改变 staged tree OID、`candidate_sha256`、identity receipt 或五份 link report 的候选绑定。

自动 push/PR 只有在权威 native source 或 producer recipe digest 变化时才运行native jobs（dispatch 仍按显式要求），
`cancel-in-progress: false`，手工 publish 仍只能由 jiejiebox dispatch 触发。native 未变但 Go 文件或 Go module 文件变化的普通
push/PR 运行轻量 `go-only-check`：purego compile-only 全部包/测试、builder/workflow tests 与不需 native engine 的 Go contract tests；
不下载、不编译 libcronet。新身份机制只接受带有上述 provenance record 的
新产物；历史上没有该记录的 artifact 失败关闭，不应伪造成已验证。第一次启用新 producer 需要一次新的原生 generation；
之后同身份的 go-only 才能复用其记录。本次改动不改 JiejieBox 当前 86ab pin。

一次性迁移用显式 `seed_upgrade=true`（仅手动、`publish=true`、`profile=jiejiebox`、`reuse_run_id` 为空、非 go_only/validate_only）：
必须实际执行五个 native 生产 job（seed-upgrade 时禁用 build artifact cache，不允许空缓存 package），新产物全部有 identity 且对应 API 目标 job 的 `Build` step 为 `completed/success`，上一 published `go` 代五个目标全部没有任何 identity 记录，并且新五个 native payload 与旧代逐字节相同。只补观察证据，不改 native 字节；旧记录已有 identity 时再次使用、仅部分旧记录、任一 payload 改变、历史/复用 run、attempt 或 Build step 不符都拒绝。未启用该标志时 `validateNativeRefreshEvidence` 的真实字节刷新规则完全不变。

## 验证入口（在 JiejieBox 仓）

```bash
bash scripts/ci/verify-cronet-provenance.sh                    # 比对解析图与 release/cronet-provenance.txt
bash scripts/ci/verify-cronet-provenance.sh --record apple      # 仅在换代时重写记录
bash scripts/ci/verify-cronet-ios-archive.sh                    # 取回并核对 Apple 归档
```


[![Reference](https://pkg.go.dev/badge/github.com/sagernet/cronet-go.svg)](https://pkg.go.dev/github.com/sagernet/cronet-go)

Go bindings for [naiveproxy](https://github.com/klzgrad/naiveproxy).

## Supported Platforms

| Target        | OS      | CPU   |
|---------------|---------|-------|
| android/386   | android | x86   |
| android/amd64 | android | x64   |
| android/arm   | android | arm   |
| android/arm64 | android | arm64 |
| darwin/amd64  | mac     | x64   |
| darwin/arm64  | mac     | arm64 |
| ios/arm64     | ios     | arm64 |
| ios/amd64     | ios     | amd64 |
| linux/386     | linux   | x86   |
| linux/amd64   | linux   | x64   |
| linux/arm     | linux   | arm   |
| linux/arm64   | linux   | arm64   |
| linux/loong64 | linux   | loong64 |
| windows/amd64 | win     | x64     |
| windows/arm64 | win     | arm64 |

## System Requirements

| Platform      | Minimum Version |
|---------------|-----------------|
| macOS         | 12.0 (Monterey) |
| iOS/tvOS      | 15.0            |
| Windows       | 10              |
| Android       | 5.0 (API 21)    |
| Linux (glibc)       | glibc 2.31 (loong64: 2.36) |
| Linux (musl)        | any (loong64: 1.2.5)       |

## Downstream Build Requirements

| Platform                             | Requirements                    | Go Build Flags                    |
|--------------------------------------|---------------------------------|-----------------------------------|
| Linux (glibc)                        | Chromium toolchain              | -                                 |
| Linux (musl)                         | Chromium toolchain              | `-tags with_musl`                 |
| macOS / iOS                          | macOS Xcode                     | -                                 |
| iOS simulator/ tvOS / tvOS simulator | macOS Xcode + SagerNet/gomobile | -                                 |
| Windows                              | -                               | `CGO_ENABLED=0 -tags with_purego` |
| Android                              | Android NDK                     | -                                 |

## Linux Build instructions

```bash
git clone --recursive --depth=1 https://github.com/sagernet/cronet-go.git
cd cronet-go
go run ./cmd/build-naive --target=linux/amd64 download-toolchain
#go run ./cmd/build-naive --target=linux/amd64 --libc=musl download-toolchain

# Outputs CC, CXX, and CGO_LDFLAGS=-fuse-ld=lld
export $(go run ./cmd/build-naive --target=linux/amd64 env)
#export $(go run ./cmd/build-naive --target=linux/amd64 --libc=musl env)

cd /path/to/your/project
go build
# go build -tags with_musl
```

### Directories to cache

```yaml
- cronet-go/naiveproxy/src/third_party/llvm-build/
- cronet-go/naiveproxy/src/gn/out/
- cronet-go/naiveproxy/src/chrome/build/pgo_profiles/
- cronet-go/naiveproxy/src/out/sysroot-build/
```

## Windows / purego Build Instructions

For Windows or pure Go builds (no CGO), you need to distribute the dynamic library alongside your binary.

### Download Library

Download `libcronet.dll` (Windows) or `libcronet.so` (Linux) from [GitHub Releases](https://github.com/sagernet/cronet-go/releases).

### Build with purego

```bash
# Windows (purego is required)
CGO_ENABLED=0 GOOS=windows GOARCH=amd64 go build -tags with_purego -o myapp.exe

# Linux with purego (optional, for dynamic linking)
CGO_ENABLED=0 go build -tags with_purego -o myapp
```

### Distribution

Place the library file in the same directory as your executable:
- Windows: `libcronet.dll`
- Linux: `libcronet.so`

### For Downstream Developers

The `go` branch holds the libraries. The same commit supplies the
`github.com/sagernet/cronet-go/lib/*` modules. Pin this commit. Read the library file from it:

```bash
git init cronet-go-lib
git -C cronet-go-lib remote add origin https://github.com/sagernet/cronet-go.git
git -C cronet-go-lib sparse-checkout set --no-cone /lib/windows_amd64/libcronet.dll
git -C cronet-go-lib fetch --depth=1 --filter=blob:none origin "$CRONET_GO_VERSION"
git -C cronet-go-lib checkout FETCH_HEAD
```
