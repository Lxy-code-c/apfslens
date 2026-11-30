//go:build windows && !webview2_memdll
// +build windows,!webview2_memdll

package webviewloader

// WebView2Loader 默认为空：不带 webview2_memdll 构建标签时不做内存加载，
// 只走系统里的原生 WebView2Loader.dll（Edge WebView2 运行时自带）。
// 需要把 DLL 编进二进制时，把对应架构的 DLL 放到 sdk/<arch>/ 下并加
// -tags webview2_memdll 构建。
var WebView2Loader []byte
