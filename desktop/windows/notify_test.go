package desktopwin

import (
	"encoding/base64"
	"strings"
	"testing"
	"unicode/utf16"
)

func TestToastTextSanitizesAndTrims(t *testing.T) {
	if got := toastText("  标题\r\n正文\t结束  "); got != "标题 正文 结束" {
		t.Fatalf("toastText=%q", got)
	}
	if got := toastText("Don't & <stop>"); got != "Don't & <stop>" {
		t.Fatalf("toastText 特殊字符=%q", got)
	}
}

func TestPSLiteralEscapesSingleQuote(t *testing.T) {
	if got := psLiteral("it's"); got != "it''s" {
		t.Fatalf("psLiteral=%q", got)
	}
}

func TestToastLaunchURL(t *testing.T) {
	if got := toastLaunchURL(""); got != "minicode://open" {
		t.Fatalf("empty url=%q", got)
	}
	if got := toastLaunchURL("s 1"); got != "minicode://open?session=s+1" {
		t.Fatalf("session url=%q", got)
	}
}

func TestBuildToastScriptContainsToastContract(t *testing.T) {
	script := buildToastScript("会话已完成", "it's done", "minicode://open?session=s-1")
	for _, part := range []string{
		"ToastText02",
		"CreateTextNode('会话已完成')",
		"CreateTextNode('it''s done')",
		"SetAttribute('launch', 'minicode://open?session=s-1')",
		"SetAttribute('activationType', 'protocol')",
		toastAppID,
		"ToastNotificationManager]::CreateToastNotifier",
		"\r\n",
	} {
		if !strings.Contains(script, part) {
			t.Fatalf("脚本缺少 %q:\n%s", part, script)
		}
	}
}

func TestEncodePowerShellCommandRoundTrip(t *testing.T) {
	script := "Write-Output '你好'\r\n"
	encoded := encodePowerShellCommand(script)
	raw, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		t.Fatalf("base64: %v", err)
	}
	if len(raw)%2 != 0 {
		t.Fatalf("UTF-16LE 字节数奇数: %d", len(raw))
	}
	units := make([]uint16, len(raw)/2)
	for i := range units {
		units[i] = uint16(raw[i*2]) | uint16(raw[i*2+1])<<8
	}
	if got := string(utf16.Decode(units)); got != script {
		t.Fatalf("解码=%q", got)
	}
}

func TestPowerShellExecutableUsesSystemRoot(t *testing.T) {
	t.Setenv("SystemRoot", `C:\Windows`)
	if got := powershellExecutable(); got != `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe` {
		t.Fatalf("powershell=%q", got)
	}
	t.Setenv("SystemRoot", "")
	if got := powershellExecutable(); got != "powershell.exe" {
		t.Fatalf("fallback powershell=%q", got)
	}
}
