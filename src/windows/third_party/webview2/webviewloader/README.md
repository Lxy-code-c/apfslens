This directory contains the embedded WebView2Loader SDK files, as well as the code for loading the WebView2Loader.

The WebView2 SDK is redistributed under the 3-Clause BSD License. A copy of the license is included in the sdk folder.

## 构建说明（本仓库改动）

`sdk/` 下默认不带 WebView2Loader.dll（微软的二进制产物，不随源码分发），
所以默认构建不会把它编进二进制，而是运行时调用系统里的原生
WebView2Loader.dll（Edge WebView2 运行时自带），干净 clone 即可编译。

若确实要把 DLL 打包进 exe：

1. 按目标架构把 `WebView2Loader.dll` 放到 `sdk/x64`、`sdk/x86` 或 `sdk/arm64`；
2. 构建时加 `-tags webview2_memdll`。

以前是把 DLL 路径写成无条件 `//go:embed`，而 `.gitignore` 又忽略了 `*.dll`，
结果干净 clone 直接报 `pattern sdk/x64/WebView2Loader.dll: no matching files found`。
