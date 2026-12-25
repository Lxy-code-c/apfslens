# ApfsLens

**把一个 Mac 格式化过的盘，当透明的来看。**

插上盘、双击打开，就能看到里面的卷、目录和文件，想留哪个导出哪个。Windows / Linux / macOS 三平台都是图形程序，没有命令行入口，也不需要装任何 WebView 或驱动。

界面只是本地页面（只监听 `127.0.0.1`，不联网），后端用 Go 自己解析 APFS：容器、卷、目录、文件、快照全部自解析。

## 能做什么

- 自动识别 GPT / MBR / Apple 分区表，找出 APFS 分区（也支持直接给整块分区或镜像文件）
- 卷列表（名称、角色、密封、加密、是否可用）、目录浏览、文件导出、卷内搜索、快照浏览
- 隐藏项（`.` 开头，如 `.DS_Store`、`._*`）在列表、搜索、导出三处全部屏蔽
- 高分屏友好：Windows 启动即声明每显示器 DPI 感知，125%–250% 缩放下按物理像素渲染
- 命令行版从 1.0.20 起支持**真写入**：新建文件、覆盖成不同大小、删除文件；1.0.21 起再补**新建目录、改名/移动、删除空目录**（原地改元数据 + 递增 checkpoint，写前留块日志、失败整批回滚，`apfsck` 校验通过）；边界见 [docs/USAGE.md](docs/USAGE.md#写入二真写入新建覆盖含改大小删除)
- Windows 版另有：格式化 / APFS 模板还原、**按需挂载**（只读 WebDAV + `net use` 映射盘符，不复制整卷、不占等量空间）、镜像挂载（复制整卷再映射）、FileVault 解锁、一键诊断、**原地写回**（把本地同尺寸文件覆盖回卷内，带备份与回滚）、**图形界面里的真写入**（新建文件夹、新建文件、覆盖改大小、改名/移动、删除，1.0.22 起）

## 仓库结构

```
src/windows/     Windows 版（Go + WebView2 原生窗口，界面与图标编进 exe）
src/cross/       Linux / macOS 版（纯 Go 无 cgo，系统浏览器当窗口）
native/          Windows 辅助引擎源码：C++ 并行搬运、C 分区交叉核对
tools/           诊断报告排版脚本、测试镜像生成器
packaging/       .app 打包脚本、Info.plist、Linux .desktop
assets/icons/    一套图标三种格式：.ico / .icns / png
docs/            USAGE.md（使用说明）、ARCHITECTURE.md（结构与实现约束）
```

细节见 [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md)，使用与排障见 [docs/USAGE.md](docs/USAGE.md)。

## 构建

需要 Go 1.27（`GOTOOLCHAIN=go1.27.1`）。

```bash
make windows    # apfslens-x64.exe / apfslens-x86.exe / apfslens-arm64.exe
make linux      # apfslens-linux-x64 / apfslens-linux-arm64
make darwin     # apfslens-macos-arm64 / apfslens-macos-x64
make package    # Linux 目录（.desktop + png）+ macOS .app（.icns）
make test       # 单元测试（需要 APFS 测试镜像，见下）
make vet        # 两侧 go vet
make native     # Windows 辅助引擎（需要 mingw-w64，可选）
```

测试镜像可以自己生成（来源是一份 macOS 的 dmg）：

```bash
go run ./tools/mk-test-image -src test.dmg -out /tmp/apfs.img
```

## 与 Paragon / MacDrive 的差别

同一件事做不到的部分直说：本项目的「挂载」不是内核文件系统挂载。默认走**按需挂载**——Windows 自带 WebClient 把本机只读 WebDAV 映射成盘符，读哪个文件才读哪个块，不占等量空间、没有驱动；另一条「镜像挂载」是复制整卷再 `DefineDosDevice`/`subst`，会占等量磁盘、丢符号链接与资源叉。两条挂载都是只读，不能往里新建/删除文件，改名改大小也不做。要真正改卷内内容有两条路子：Windows 界面上的「写回」替换同尺寸文件，「新建文件夹 / 新建文件 / 改名 / 删除」做真写入（1.0.22 起界面可用；命令行 `--write-*` 1.0.20 起，见下文边界）。换来的是免费、单 exe、不装驱动、不签内核驱动、三个架构都能跑。详细边界见 [docs/USAGE.md](docs/USAGE.md#挂载到底是什么意思)。

## Windows 映射盘符（1.0.16）

「按需挂载」走的是本机只读 WebDAV + Windows 自带 WebClient（`net use`），不装任何驱动、不分配物理分区盘符。
映射失败时程序会自动把 WebClient 服务设为按需启动并启用 Basic-over-HTTP（`BasicAuthLevel=2`），再重试一次。
1.0.16 修了 `net use` 的参数顺序（密码必须在 `/user` 之前），这是之前部分机器报「网络名不再可用」的直接原因。

## 版本

语义化版本：`1.0.0` → `1.0.1` → `1.0.2` …… 每个版本都有 GitHub Release 与 [CHANGELOG](CHANGELOG.md) 记录。

## License

MIT，见 [LICENSE](LICENSE)。
