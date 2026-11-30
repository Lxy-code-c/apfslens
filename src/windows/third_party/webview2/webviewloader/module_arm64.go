//go:build windows && arm64 && webview2_memdll
// +build windows,arm64,webview2_memdll

package webviewloader

import _ "embed"

// 仅在显式开启 webview2_memdll 构建标签、且 sdk/arm64/WebView2Loader.dll
// 已放到位时才编进二进制。默认关闭：DLL 是微软的二进制产物，不入库，
// 未打标签的干净 clone 也能正常编译（走系统原生 WebView2Loader）。
//go:embed sdk/arm64/WebView2Loader.dll
var WebView2Loader []byte
