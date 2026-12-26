## 1.0.23
- **catalog B 树能分裂了：小卷一个目录从只能放 11 个文件变成 111 个。** 之前 64MiB 的 mkapfs 小卷里，catalog 根叶节点只剩 4056 字节，第 12 个文件就报「节点剩余空间不足」。现在放不下时自动分裂：
  - 从叶子沿路径逐层切：每层按「两半都能放下」找切点，左半另开新块、右半另开新块，父节点里把指向老节点那条换成新左半，再按排序位置插入右半的首页键；父节点也放不下就继续往上切。
  - 根被切开时新造一个 level+1 的根（对象类型 `0x2`、subtype 仍是 catalog），卷超级块 `RootTreeOid` 与 `next_obj_id` 同步更新。
- 分裂相关的几条硬约束（踩过坑，都写进注释了）：
  - 新块、新对象号都要登记进对象映射，并且记录同时 append 进内存索引，否则提交时解析不到（「对象映射里找不到对象」）。
  - 对象号永不复用：已登记过的 oid 一律跳过，否则同一事务里同一个 oid 出现两条记录会把映射搞坏（`transaction id in omap key doesn't match block`）。
  - 被替换掉的旧节点退役顺序必须是「映射标删除（paddr 置 0）→ 块归还 → 卷 `fs_alloc_count` 减 1」，先放块会被文件数据复用，读到垃圾（`bad checksum`）。
  - 原地改写老块时沿用块里原有的事务号；新造节点才用新事务号，且映射记录的键与之相同。
  - 定长节点（对象映射）TOC 必须按 apfsck 公式预分配，按记录数缩小会被判 `B-tree node not sane`。
- 复测：`go vet` 干净、`go test ./`（含 7 个极端测试 + apfsck 集成）全通过；`TestXManyFilesOneDir` 现在建到 111 个文件、每步 apfsck 干净、首/中/末文件回读内容正确。
- 已知边界：第 112 个文件卡在 extentref 树（每文件一条 extent 记录，那棵树还没做分裂），下一版处理。

## 1.0.22
- **Windows 图形界面接入「真写入」**：不用再开命令行。文件列表里每个条目多了「改名」「删除」两个按钮，工具栏多了「新建文件夹」与「新建文件…」：
  - 新建文件夹：弹窗填名字 → 建目录 inode（无 DSTREAM）+ 目录项 + 父目录子项数 +1 + 卷 `num_directories` +1。
  - 新建文件：先选本地文件，再填卷内文件名；同名已存在时勾「覆盖」即改大小写入，旧数据块回收。
  - 改名：只填名字＝原地改名，填 `子目录/新名字`＝同卷内移动；禁止把目录移进自己或子孙。
  - 删除：文件直接删；目录只删空目录，非空明确拒绝，不做递归删除。
- 引擎跨平台化：`wdev` 的设备句柄从 `*os.File` 改成 `wBackend` 接口（`ReadAt`/`WriteAt`/`Sync`）。Windows 侧 `winDevice` 补 `Sync()`（`FlushFileBuffers`），于是同一套写入引擎在 Linux/macOS（`*os.File`）和 Windows（`winDevice`）上跑同一份代码，`src/windows` 里的引擎文件与 `src/cross` 逐字相同。
- 修 Windows 设备读缓存导致写入后回读读到旧内容的问题：写盘后按 4K 块范围失效重叠缓存（`invalidateCache`）。不修的话引擎自己的「写完回读校验」会误判失败并把一次成功写入整批回滚。
- 写入流程（GUI）：先关掉同一块盘的只读缓存句柄 → 单独 `openWinDeviceRW` 开可写句柄 → 解析容器/卷 → 引擎操作 → `commit`（递增 checkpoint）→ `Sync` 落盘 → 释放只读缓存让界面刷新。提交前任何失败整批丢弃，盘上零改动。
- 单独新增 `src/windows/writeops_windows.go`（`apiApfsMkdir`/`apiApfsRename`/`apiApfsDelete`/`apiApfsPutFile`/`apiPickPutFile`），RPC 表与 WebView2 绑定同步登记；界面用 `S.snap` 判断快照视图，快照下不显示任何写按钮。
- 新增测试 `TestApfsWriteNonFileBackend`：用一个**不是 `*os.File`** 的设备对象跑「建目录 → 写文件 → 改名 → 删文件 → 删目录」全套，每步 `apfsck` 校验——这正是 Windows 图形界面走的那条路径。
- 复测：`go vet` 干净、`go test ./`（含 apfsck 集成用例）全通过、linux/darwin/windows 交叉编译通过；三个架构的 GUI exe 均为 `subsystem=2 (GUI)` 且带 `.rsrc`。

## 1.0.21
- **新增目录与改名能力（命令行）**：`--write-mkdir` 新建目录、`--write-rename` 改名/跨目录移动、`--write-del` 现在也能删空目录（非空目录明确拒绝）。
  - 建目录：插入目录 inode（无 DSTREAM 扩展字段，子项数写 0——写 1 会被 `apfsck` 当成已有 1 个子项）+ 目录项 + 父目录子项数 +1，卷的 `num_directories` +1、`next_obj_id` +1。
  - 改名：删旧目录项、插新目录项（保留文件号与创建时间）、重写 inode 的 NAME 扩展字段与 `parent_id`；跨目录时两边父目录子项数一减一增。`setInodeName` 只改 NAME 那一段数据、其余字节原样保留，长度变化时重算 8 字节对齐。
  - 防呆：不允许把目录移进自己或自己的子目录（沿 parent 链回溯判断）；目标已存在、源不存在、父目录不存在、目录非空都明确报错，且都在提交前拒绝（盘上零改动）。
- 主入口的参数分发改成表驱动（`--write-*` / `--webdav` 一张表），以后加命令不用再复制三段 for 循环。
- 测试：新增 `TestApfsWriteMkdirRenameRmdir`（建目录→目录内建文件→同目录改名→跨目录移动→目录改名→非空拒绝删除→删文件→删空目录，每步 `apfsck` 校验）与 `TestInodeNameRoundTrip`（长名↔短名互换，inode 头 92 字节不动）。
- 复测：`go vet` 干净、`go test ./...` 全通过、linux/macOS/Windows 交叉编译通过。

## 1.0.20
- **新增真写入能力（命令行）**：`--write-put` 新建文件、`--replace` 覆盖成不同大小、`--write-del` 删除文件。不再是只能同尺寸替换。实现方式为「原地改元数据 + 递增 checkpoint」：目录树插/删目录项与 inode、file extent 与 extentref 登记/注销、空间位图标记/释放、重算 Fletcher-64 校验和与页脚计数、checkpoint 映射块与卷超级块写进环里下两个槽；所有改动块先进内存日志，任何一步失败整批回滚，盘上不留半截。
- 校验口径：`mkapfs` 造镜像 + `apfsck` 查结构。新建单文件、10 KB 多块文件、0 字节空文件、覆盖改小、删除、删除后同名重建、连续 10 个事务（checkpoint 环绕）全部 `apfsck` 退出 0，只读解析层回读逐字节一致。新增 `src/cross/apfswrite_test.go`（`APFS_MKFS`/`APFS_CK` 未设时跳过）。
- 开发中踩掉并固化下来的格式细节（都已写进代码注释）：对象头 `o_type` 在 0x18；checkpoint 映射项 40 字节、`fs_oid`/`oid`/`paddr` 在 16/24/32；定长 KV 节点 TOC 是 4 字节 `apfs_kvoff`；`apfs_omap_val` 的 paddr 在值内偏移 8；目录项键头 `obj_id_and_type` 是「类型占高 4 位」；`btn_free_space` 的 `off` 是已用 key 字节；CIB/CAB 的 chunk 数组起点 0x28；卷 SB 的 `fs_alloc_count` 在 0x58；目录项键是否带哈希由卷 incompat 位决定（不是节点标志）。
- 修覆盖路径的父目录子项数：`--replace` 时旧目录项已删，`nchildren` 一增一减应抵消，原先净加 1 导致 `apfsck` 报 `wrong directory child count`。
- 修删除路径的空间位图回写：原先 `flushSpaceman` 只在「分配过块」时执行，纯删除操作释放了块却不写回位图，`apfsck` 报 `bad allocation bitmap`。
- 扩展记录树：允许删空根叶子（非根叶子仍拒绝），并修正页脚重算条件——物理树（extentref）也是变长 KV，key 数必须跟着改，原先按「物理树」整体跳过导致页脚计数错。
- 新增 `src/cross/dev_windows.go`：补上 Windows 的设备长度探测（`GetFileInformationByHandle` + `IOCTL_DISK_GET_LENGTH_INFO`），跨平台命令行版现在可以交叉编译到 Windows，`--write-put` / `--write-del` / `--write-back` 在 Windows 命令行同样可用（图形界面版的按钮仍待接）。
- 边界（明确拒绝，不冒险）：加密卷、快照视图、卷上有快照、稀疏/压缩/硬链接/克隆、非 ASCII 文件名、B 树叶子放不下（不分裂节点）、父目录不存在。不建目录、不改名。
- 写入前检查卷的 `unmount_time`：为 0 时提醒「这卷没干净卸载过，若正被系统挂载使用，写盘会与系统缓存冲突」，只提醒不强行拒绝。
- 新增抗畸形用例 `TestApfsWriteCorruptImageNoPanic`：随机改字节 200 次 + 把元数据区 8 字节整段填 0xFF 200 次，写入路径从不 panic（该校验依赖 checkpoint 与对象校验和，坏结构一律拒绝）。
- 复测：cross `go vet` 干净、`go test ./...` 全通过（含 apfsck 集成用例）、linux/macOS/Windows 三平台交叉编译通过。

## 1.0.19
- 修掉写回备份的致命错误：`Original()` 原来先试 `ReadAt(buf, 0)`，而文件数据块在容器里的物理偏移根本不是 0，容器头又恰好不短于文件、不报错——备份文件里存的其实是超级块。用户以为有回滚，真回滚时写进去的是垃圾。现在一律按数据段逐段读，并用真实镜像校验备份 sha256 与文件内容一致。
- 写完回读改成「先全部写 → Sync 落盘 → 再逐段读回」，避免同句柄读到页缓存冒充介质校验通过；`offsetWriter` 同步转发 Sync。
- 克隆/硬链接引用扫描改为包含隐藏文件与隐藏目录（`listDirOpt(..., true)`）：原来扫不到 `.` 开头文件里的共享块，写回可能改坏另一份数据。
- 修跨平台 GUI 无参启动 panic：`os.Args[1]` 未判长度，Linux/macOS 直接 `index out of range`；改为长度判断后再看 `--write-back`。
- 修扫描预算计数口径：按「扫描的文件数」计，不再按命中的块数，避免大文件自身块数超过预算被误判为「卷内文件太多」。
- 复测：真实 10 MB APFS 容器上写回往返（写 A→读回一致→写回原文一致）、备份文件与源 README.md sha256 相同；尺寸差 1 字节/目录/快照视图/只读句柄四条拒绝路径全过；cross 全量 `go test` 与 `go vet` 干净，Windows x64/x86/arm64 编译通过。

## 1.0.18
- 盘符被占用时给出可操作提示：以前只说"已被占用"，现在说明可能是上次异常退出的残留映射或用户自己的网络盘，并给出 `net use X: /delete` 的处理办法。
- `net use` 失败信息里识别 1219（同服务器不同凭据的旧会话）与 85（本地设备名已用），直接附上清理命令，少让用户自己猜。
- 退出时先给 WebDAV 服务器 2 秒优雅关停再强制关闭：正在资源管理器里复制文件的客户端不会被一刀切断。
- 新增模糊测试：`FuzzParseRange`（30 万次输入，任何 Range 头不得 panic 或产出越界区间）、`FuzzApfsPath`（路径编码不得漏过 `..`）；各跑 20 秒通过。
- 复测：cross `go vet` 干净、linux/macOS 四个目标编译通过；Windows x64/x86/arm64 `go vet` 干净；真实 10 MB 容器 E2E 全通过（401/OPTIONS/PROPFIND miss/GET sha256 与源文件一致 2677 字节/Range 206/非法 Range 200/304/PUT 405/`--path-as-is` 三种穿越 400/HEAD 200）。

## 1.0.17
- Windows 侧 WebDAV 与 cross 侧对齐：`PROPFIND` 目录列表走 `listDirT`，同样回 `X-Dav-Cache: hit|miss`；两侧行为一致，真机排查不用怀疑"是不是 Windows 那份没缓存"。
- Basic 鉴权改成定长时间比较（`crypto/subtle`）：两侧同步。密码比对不再泄漏"前几位对了"的时间差。
- `net use` 失败（含自动修 WebClient 后重试仍失败）时先 `net delete` 掉可能残留的半条映射再报错，不留一个打不开的死盘符。
- 复测：cross 全量用例通过；Windows `go vet` 干净、x64 编译通过；真实 10 MB 容器上新增 E2E —— 错误用户名 401、`HEAD` 带 Content-Length/ETag、非法 Range 回 200 整段、`Depth: 0` 只 1 条响应、GET 目录 404、DELETE 405、缓存 5 秒过期后重新 miss、8 并发 GET 校验和一致、4 个并发 Range 与整段切片逐字节吻合。

## 1.0.16
- **修 `net use` 参数顺序（Windows 映射盘符失败的直接原因之一）**：`net use <盘符> <地址> <密码> /user:<用户>` 的密码必须写在
  `/user` 之前。原顺序把密码当成下一台设备名，`net.exe` 会回「网络名不再可用」。已按官方语法改正，并在代码里注明原因。
- **修「暂停后点继续」会起第二个复制循环**：`mountRec` 新增 `running` 标记。复制循环在暂停里原地等待时，继续只清标记、
  不再新起 goroutine；真正需要重跑时才起。另外从「部分完成」重启会把进度归零，避免同一批文件被数两遍。
- **暂停落在最后一刻的处理**：全部文件已复制完才收到暂停时，按「完成」收尾，不再标成 `partial` 吓人。
- **WebDAV**：新增 `X-Dav-Cache: hit|miss` 响应头（真机上可直接确认目录缓存生效）；GET 遇到穿越路径回 `400` 而不是 `404`；
  `PROPFIND` 的目录列表走同一套缓存并把命中信息带出来。
- 新增 `webdav_test.go`：`parseRange` 13 组边界（后缀、越界、反向、多段、非法单位、0 字节盘）；`hrefOf` 中文/空格/`#`/`?` 转义与目录斜杠；
  `apfsPathOf` 三种穿越写法（含 `%2e%2e`）必须拒绝。
- 验证：cross 全量用例通过；Windows `go vet` 干净；五平台（win x64/x86/arm64、linux amd64/arm64、macOS x64/arm64）编译通过；
  真实 10 MB 容器上 E2E：401/OPTIONS/PROPFIND（miss→hit）/GET sha256/Range 200-299 逐字节一致/If-None-Match 304/PUT 405/穿越 400。

## 1.0.15
- **目录列表缓存（WebDAV）**：`PROPFIND` 的 `listDir` 结果按路径缓存 5 秒、上限 64 条（超了整表清空）。资源管理器打开一个目录会连发一次 `PROPFIND(1)` 加若干子请求，以前每次都重走 B 树，大目录（几千文件）会明显迟滞。
- **镜像挂载可暂停/继续**：`mountRec.Paused` + 复制循环里的暂停等待（300 ms 轮询，不退出循环，随时可继续）；`apiApfsMountPause` 只对「复制中」的挂载生效，已完成或已出错的直接回一句原因，不假装有效果；界面卡片上出现「暂停复制 / 继续复制」，状态标签显示「已暂停」。复制完成自动清暂停位。
- 验证：cross 全量用例通过；Windows `go vet` 干净；三架构编译通过；界面三块内联 JS `node --check` 通过。

## 1.0.14
- **按范围读（不白读前面）**：`readFileRange(path, snap, off, length, w)` 直接定位到逻辑偏移所在的数据段，起点之前的数据**一个字节都不读**。以前取文件中间一段（WebDAV 的 `Range`、播放器取帧、预览分段拉取）都得从第一个数据段顺序读一遍再丢掉。
- 元数据解析收敛到 `fileMetaOf`：全量读、按范围读、写回守卫三处共用一份（大小、数据段、资源叉、decmpfs 头），不再各写一遍解析。
- `copyExtentsRange` 保留原语义：数据段重叠「先到先得」、空洞补零、尾部无数据段补零；`copyExtents` 变成它的 `[0, size)` 特例。压缩文件（decmpfs）没法跳读，改用流式 `skipWriter` 边解边丢，不占内存。
- **WebDAV 支持条件请求**：`ETag`（`"size-mtime"`）与 `If-None-Match` / `If-Modified-Since` 命中直接回 `304`，资源管理器刷新目录不再重复读盘。
- 新增用例 `readrange_test.go`：① 11 组 (offset,length) 与全量读切片逐字节比对（含空洞首字节、跨段、越界、0 长度）；② 用计数 `ReaderAt` 证明「读空洞一次设备都不碰」「取第二段中间只读 300 字节且起始物理偏移精确」；③ 重叠段先到先得 + 尾部补零；④ 真镜像上 6 个偏移与全量读一致。
- 验证：cross 用例全过（含写回 5 例）；Windows `go vet` 干净；三架构编译通过；真实镜像上 `GET` sha256 未变、`Range: 1000-1499` 回 `206` 且长度 500、`If-None-Match` 回 `304`。

## 1.0.13
- **按需挂载（新）**：Windows 卷卡上的「按需挂载」把卷做成 `127.0.0.1` 上的**只读 WebDAV**，再用系统自带 WebClient `net use` 映射成盘符——**不复制整卷、不占等量磁盘空间**，打开哪个文件才读哪个块。旧的「镜像挂载」（复制整卷到 LOCALAPPDATA 再 subst）保留为次要入口。
- WebDAV 只实现 `OPTIONS/PROPFIND/GET/HEAD`，所有写方法返回 `405`；Basic 认证密码是每次启动随机生成的 32 位十六进制串，只存在进程内存里；监听只绑 `127.0.0.1`，不对外网暴露。
- 支持 `Range`（含 `bytes=N-`、`bytes=-N`），资源管理器分段拉取大文件不会整段重读；`PROPFIND` 手写干净 `multistatus`（根元素声明一次 `xmlns`，`ETag` 引号原样输出，避免 WebClient 解析差异）。
- 首次挂载失败会自动 `sc config/start WebClient` 并把 `BasicAuthLevel` 设为 2，改了什么在界面提示里列出；退出程序与「断开」都会 `net use /delete`，`/persistent:no` 不写开机映射表。
- 验证（Linux 侧同一份协议实现，真实 10 MB APFS 容器）：`OPTIONS` 返回 `DAV: 1` 与 `Allow`；`PROPFIND Depth:1` 列出根与 `README.md`（2677 字节、ETag、Last-Modified）；`GET` 内容 sha256 与镜像块区逐字节一致；`Range: bytes=100-199` 与 `bytes=-50` 均为 `206` 且内容与镜像对应区间一致；`HEAD` 头正确；`PUT`/`DELETE` 均 `405`；无密码 `401`；`..` 穿越与不存在路径不返回内容；服务跑完镜像哈希不变。
- Windows 侧：`GOOS=windows go vet` 干净，x64/x86/ARM64 三架构编译通过，exe 内嵌核对 `apiWebdavMount`/`apiWebdavUnmount`/`apiWebdavSelfCheck`/「按需挂载」/「打开文件时才读盘」；界面三块内联脚本 `node --check` 通过。
- 真机未验的部分说清楚：`net use` 到本机 WebDAV 这条链路需要在真实 Windows 上跑（云主机没有 Windows，也无法模拟 WebClient 行为）；被精简过的系统可能缺 WebClient 服务。

## 1.0.12
- **Windows GUI 接入写回**：文件行多一个「写回」按钮（快照视图下自动隐藏）→ 系统文件对话框选本地文件 → 先按卷内实际大小核对尺寸（不一致直接在界面上拒绝，按钮不给点）→ 必须手动勾选确认 → 写入。写失败弹窗给出备份路径与「回滚」按钮，回滚就是拿 `<本地文件>.apfslens-orig` 再写一遍。
- 后端 `apiWriteBack` 全流程守卫沿用 cross 侧已测过的那套（加密卷/快照视图/卷有快照/压缩/稀疏/目录/符号链接/0 字节/硬链接/克隆全卷扫描/尺寸）；写前 `plan.Original` 落备份 → `openWinDeviceRW` 单独开写句柄（不复用容器缓存里那个只读句柄）→ `plan.Overwrite` 每 1 MB 回读比对 → 成功后 `dropAPFSHandle` 丢掉容器与块缓存，否则界面会继续显示旧内容。
- 新增 `apiPickWriteFile`（PowerShell 文件对话框，拿真实路径而不是把整个文件塞进 JS 内存）与 `apiApfsStat`（写前核对大小）。
- 验证：JS 三块脚本 `node --check` 通过；`GOOS=windows go vet` 干净；三架构编译通过；写回核心逻辑与 cross 侧同一份代码，已在真实 APFS 容器上测过（见 1.0.11）。

## 1.0.11
- **新增「原地写回」（实验，仅命令行）**：把卷内文件的内容替换成同尺寸的另一份内容，写在其已分配的数据块上。不改元数据/不分配空间，所以不涉写事务；`--write-back <镜像> <偏移> <卷内路径> <本地文件>`。
- 守卫（全部 fail closed）：加密卷、快照视图、卷上有快照、decmpfs 压缩、稀疏文件、目录/符号链接、0 字节、硬链接、**APFS 克隆**（全卷引用扫描，扫不完也拒绝）、尺寸不一致。
- 写前把原内容备份到 `<本地文件>.apfslens-orig`，每 1 MB 写完立即回读比对，异常即停。
- 实测（真实 APFS 镜像 `test.dmg` 抽出的 10 MB 容器）：覆盖 `README.md` 2677 字节 → 重新打开容器读取内容一致、块布局未变 → 再写回原文也成功；尺寸差 1 字节、目录、快照视图、只读句柄四种拒绝路径各有用例。cross 侧 13 个用例全过。
- 图形界面暂未接入写回（Windows GUI 下一批做），本批只开放命令行，避免误点改坏用户盘。

## 1.0.10
- **解锁后读文件会串味（高危，数据正确性）**：`splicedReader` 原来按「请求起点所在的块」给整段选源，一次跨过明文/密文边界的读会整段用错来源；同时又把调用方长度直接透传给 go-fde，而它的 XTS 是逐 512 B 扇区做的，非扇区对齐会报 `length is not a multiple of sector size 512`。现在改成**整块读再切**，块长取 NXSB 的 `block_size`（4K~64K）。这个缺陷在 Linux 侧单元测试里被真实触发过（4088 起读 8 字节）。
- **FileVault 解锁推广到 Linux / macOS**：keybag → KEK → VEK → AES-XTS → 明文/密文拼接这一层改成平台无关实现，三平台同一套；加密卷卡片上给「输入密码解锁」，密码只在本进程内存里，不落盘、不进缓存键（缓存键只放密码的 8 字节指纹）。
- **解锁链路第一次有测试**：用 go-fde 造真实加密容器（keybag + XTS 密文），验证正确密码解出明文、错误密码必失败、盘上确实是密文、跨块不串味四条。
- **拿真实 APFS 容器回归解析器**：go-apfs 仓库的 `testdata/test.dmg`（Apple 工具生成）抽出裸镜像，卷 `TEST`、根目录 `README.md`（2677 B）、搜索全通。
- 版本 1.0.10。

## 1.0.9
- **移除高危入口**：`rpc_windows.go` 里有个 `apiMount(dev)`，用 `Set-Partition` 直接给物理 APFS 分区分配盘符。Windows 没有 APFS 驱动，盘符一挂上资源管理器就弹「需要格式化」，误点一次整个卷就没了。该函数与它的 `window.apiMount` 绑定、「挂载」页的 `#btnMount` 按钮已一并删除；挂载页现在只列本机已有卷，并明确指向 APFS 页的「挂载到此电脑」。
- **卸载不再能摘掉别人的盘**：`apiUnmount` 以前对任何盘符都跑 `mountvol X: /p`，等于给了程序强制摘掉任意外接盘的能力。现在先查挂载记录，只有本程序用 `DefineDosDevice`/`subst` 映射出来的镜像盘符才允许卸载，其余一律拒绝。
- **文档对齐实现**：`docs/USAGE.md` 新增「挂载到底是什么意思」与「写入为什么不支持」，把「镜像是整卷复制、占用等量磁盘、符号链接与资源叉不保留」「读盘需要管理员但不需要驱动」「Win7/8 无 WebView2 时退回浏览器窗口」写清楚。
- **挂载前先算空间**：按卷的 `Used` 核对镜像目录所在盘剩余空间，留 512 MB 余量，不够直接拒绝并给出「还差多少」，不再复制到一半把盘写满；复制途中每 8 个文件复查一次。
- **符号链接不再静默消失**：镜像复制跳过 macOS 符号链接（Windows 上要开发者模式才能建、且指向 macOS 路径），但会单独计数，同步完成后写进提示。
- 三个架构重新编译：x64 9.51 MB / x86 9.06 MB / arm64 8.65 MB，`GOOS=windows go vet` 干净，跨平台侧 8 个用例全过。

## 1.0.8 · 预览服务收口
- **预览接口没钉回环 Host（低危，纵深防御）**：主接口从 1.0.3 起要求 Host 是 `localhost`/回环 IP，但 `/f/<token>/...` 这条预览通道一直没做同样检查，还带 `Access-Control-Allow-Origin: *`。token 是 16 字节随机，实际猜不到，但两道闸门口径不一致本身就是隐患。现在预览 mux 也先判 `isLoopbackHost`，非回环一律 403；
- **预览缓存永不释放（低危，磁盘膨胀）**：`preparePreview` 把 APFS 里的文件整份落到 `%LOCALAPPDATA%\ApfsLens\preview\`，内存里的 `preItems` 超过 40 条会淘汰条目，但磁盘文件一个都不删；异常退出留下的 `.part` 也没人清。新增 `prunePreviewCache(7 天)`，在预览服务启动时删掉 `.part` 与超过 7 天的旧缓存；
- 版本号同步到 1.0.8。

## 1.0.7 · 解包落盘加固
- **APFS 条目撞 Windows 设备名（低危）**：`safeFileName` 只挡了 `\ / : * ? " < > |`、尾部点空格与 `.`/`..`，没挡保留设备名。镜像里一个叫 `CON`（或 `NUL`、`COM1`、`CON.txt`）的文件，解包时会落到控制台/空设备上——写入失败或数据被静默丢弃，解包结果与镜像内容不一致。现在命中设备名统一加 `_` 前缀（`_CON`），与 winiso 的 `Assert-SafeFileName` 取同一口径；
- **递归拷贝静默丢子树**：`copyTree` 在子目录失败、`os.Create` 失败、读取失败三处都只 `continue`，调用方拿到 `nil` 却少了一整棵子树。改为把首个错误原样上抛（该函数当前无外部调用者，属提前收口，避免以后接上时踩坑）；
- 版本号同步到 1.0.7（跳过 1.0.6：该版本号已被一份外部分发的源码快照占用，仓库内不再使用）。

## 1.0.5 · 原生拷贝任务文件加固
- **任务文件行注入**：`apfslens_native.exe` 的任务文件是逐行解析的（`src=` / `dst=` / `total=` / `ext ...`）。原先把路径直接拼进去，而 NTFS 文件名允许换行字符，路径又可能来自镜像里的条目名——带换行的路径能伪造出额外的 `ext` 行，把数据写到别的偏移。`nativeCopyExtents` 现在先校验路径不含 CR/LF，命中直接失败并回退到 Go 拷贝路径；
- **临时文件名可预测**：任务文件原来叫 `apfslens_job_<纳秒>.txt` 写在 `%TEMP%`，现改用 `os.CreateTemp`（不可预测名 + `O_EXCL`），避免被预先放好的同名文件抢走；
- 版本号同步到 1.0.5。

## 1.0.4 · 解码器拒绝畸形流
- **未定义 LZVN 操作码不再 panic**：`bad opcode` 以前直接 `panic("Bad LZVN opcode")`，一块损坏或恶意构造的压缩块就能带走整个进程。改为返回错误，由上层按"这块解不出"处理；
- **解压输出加 1 GiB 上限**：`lzshim.DecodeBuffer` 用 `io.LimitReader` 限流，避免小输入解出巨量数据把内存吃光；
- **`DecodeBuffer` 加 recover 兜底**：任何漏网的 panic 只让该块返回 `nil`，批量扫描不会被打断；
- 新增 `decode_safety_test.go`：20000 条随机流 + 全部 256 个操作码字节，断言解码器不 panic；
- 版本号同步到 1.0.4。

## 1.0.3 · 安全修复
- **本地 HTTP 接口钉死回环 Host（中危）**：`guard` 原来只比较 Origin 与 Host 是否相同，攻击者用 DNS rebinding（把自有域名解析到 127.0.0.1）即可让两者同时等于攻击者域名，从而通过检查、读本机任意文件。现在 Host 必须是 `localhost` 或回环 IP，否则一律 403，再比 Origin；用例 `TestGuardRejectsRebinding` 固化两种攻击请求；
- **NXSB 超级块块大小加白名单（中危）**：伪造 `block_size=0xFFFFFF00` 的镜像头会让 go-apfs 按 4 GB 分配，直接 `fatal error: out of memory` 退出进程（recover 也拦不住）。现只接受 4096/8192/16384/32768/65536，主超级块与检查点超级块都校验，失败不写全局变量；
- 版本号同步到 1.0.3。

## 1.0.2 · 仓库重排 + 并发与安全加固
- 仓库重新组织：`src/windows/` 与 `src/cross/` 两条产品线分开，图标归到 `assets/icons/`，文档归到 `docs/`，`releases/` 目录取消（发布走 GitHub Release）；
- 容器缓存改成**引用计数**：`openTarget` 返回释放函数，正在用的容器不会被淘汰、文件不会被关，修掉并发下随机的 "file already closed"（表现为目录空白、导出失败）；
- 本地 HTTP 加 `guard` 中间件：挡跨站 Origin（别的网站页面上的脚本读不了你的盘），单个请求的解析 panic 转成 500，不会带走整个进程；
- 测试补强：`API` 侧加了 `hidden()` 判定与根路径必须返回界面的用例；测试镜像助手兼容裸容器与 GPT 整盘镜像，新增 `tools/mk-test-image` 生成器；
- 模块命名统一到 `apfslens` / `apfslensx`，内置 lzgo 模块改 `apfslens.local`；
- 图标资源、打包脚本路径随目录调整同步更新。

## 1.0.1 · 只保留英文名 ApfsLens
- 去掉中文名，产品只用 **ApfsLens**：界面标题、窗口标题、Finder 显示名、Linux 桌面入口、诊断报告、文档全部统一；
- 其余不变（可执行名、仓库名、安装包名前缀本来就是 `apfslens` / `ApfsLens`）。

## 1.0.0 · 更名 ApfsLens
- 项目整体改名：U APFS 工具 → **ApfsLens**，仓库、程序名、安装包、文档、界面标题统一；
- 版本号不再用日期式，改为语义化版本（`1.0.0` 起）；
- 可执行文件统一前缀 `apfslens-`（Windows `apfslens-x64.exe`，Linux `apfslens-linux-x64`，macOS `ApfsLens.app`）；
- Windows 原生辅助模块更名：`apfslens_native.exe`、`apfslens_probe.exe`、`apfslens_doctor.py`；日志与临时文件前缀同步为 `apfslens`；
- 功能继承上一版：高分屏 DPI 感知修复、三平台界面锐化、隐藏项（`.` 开头）全链路屏蔽。

## 2026Y11M26D-5
- 修「界面像图片、有点模糊」：Windows 版进程启动即声明**每显示器 DPI 感知 v2**（`SetProcessDpiAwarenessContext` → `shcore.SetProcessDpiAwareness` → `SetProcessDPIAware` 三级回退），高分屏/缩放 125%~250% 下 WebView2 按物理像素渲染，不再把整个窗口当位图拉伸；
- 排版锐化：正文字号 15px、行高 1.55，开启 `optimizeLegibility` 与灰度抗锯齿；去掉 600/650 这类会触发“合成加粗”的字重统一为 700；次要文字（说明、表头、占位符）对比度上调，表格改用等宽数字 + 更实的行线，整屏不再灰蒙蒙；
- Linux / macOS 版同样锐化：去掉彩色 emoji 图标（小尺寸下最易糊），换成统一尺寸的方形色点（目录=蓝、文件=灰），表格数字等宽；
- 顺带堵住一处隐藏项泄漏：目录列表读取被缓存的 `entries` 分支（绝大多数情况都走这一支）漏了 `.` 前缀过滤，`.DS_Store` / `._*` 以前仍会出现在列表里；现在列表这一层就挡掉，外加原有的搜索/下载兜底；
- 自检：三平台全部重新编译通过，Linux x64 对 APFS 测试镜像跑通全链路（扫盘 → 卷 TEST → 根目录 → README.md 2677 字节校验一致 → 隐藏项 `.DS_Store` 下载 403 → 搜索只回可见文件）。

## 2026Y11M26D-4
- 新增程序图标：Windows 内嵌 .ico（多尺寸）、macOS .icns、Linux 桌面 png，同一套视觉；
- 新增 Linux 与 macOS 图形版（纯 Go 无 cgo），双击 .app / 桌面快捷方式即开，不需要任何命令行操作；
- 两个新平台复用同一份 APFS 只读引擎：分区表自解析、卷列表、目录浏览、文件下载、卷内搜索、快照列表；
- 跨平台版列表/搜索/下载三处出口同样屏蔽 `.` 开头的隐藏项；
- 交付形态统一为图形程序（Windows exe / Linux 目录 / macOS .app）。

## 2026Y11M26D-3
- 隐藏项（`.` 开头）在**列目录、全盘搜索、大文件、快照对比、导出、挂载镜像**全链路屏蔽；
- RPC 出口再兜一层过滤，任何路径都不会把隐藏项吐给界面；
- 版本串统一为日期式命名（项目规则）。

## 2026Y11M26D-2
- 目录行整行可点进入、双击文件预览、手型指针；
- 换目录自动清空过滤词（修「点进去是空的」）；
- 目录统计（项数/文件数/合计大小）、复制当前目录路径。

## 2026Y11M26D
- 修复窗口不能滚动（grid/flex 子项 `min-height:auto` 撑高后被裁）；
- 隐藏项不再出现在列表；
- 表格/正文可读性调整，列表上方加操作提示。

## 2026Y11M25D-4
- 四引擎分工：新增 C 分区核对引擎、Python 诊断引擎；
- 「一键诊断」按钮，报告本机生成。

## 2026Y11M25D-3
- 新增 C++ 搬运引擎（>8MB 文件导出/挂载复制提速）；
- 稀疏文件按逻辑偏移写入，不再整体前移；
- 加密/压缩/大小不符时自动回退 Go 路径。

## 2026Y11M25D-2
- 修复「每个目录都触发整树扫描」导致的卡顿（Nchildren 含 `.` `..`）；
- 目录列表 10 秒缓存、大目录分页渲染、启动不再等扫描。

## 2026Y11M25D
- 修复 APFS 页脚本块语法错误导致整块不执行；
- 挂载卡显示复制进度；复制改「临时名 + 改名」避免半截文件；
- 启动脚本自最小化。
