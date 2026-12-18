package desktopwin

import (
	"encoding/base64"
	"encoding/binary"
	"log/slog"
	"net/url"
	"os"
	"os/exec"
	"regexp"
	"strings"
	"syscall"
	"unicode/utf16"

	"golang.org/x/sys/windows"
)

const (
	toastAppID   = `{1AC14E77-02E7-4E5D-B744-2EB1AE5198B7}\WindowsPowerShell\v1.0\powershell.exe`
	toastOpenURL = "minicode://open"
)

var toastLineBreaks = regexp.MustCompile(`[\r\n\t]+`)

func toastText(value string) string {
	return strings.TrimSpace(toastLineBreaks.ReplaceAllString(value, " "))
}

func psLiteral(value string) string {
	return strings.ReplaceAll(value, "'", "''")
}

func powershellExecutable() string {
	root := os.Getenv("SystemRoot")
	if root != "" {
		return root + `\System32\WindowsPowerShell\v1.0\powershell.exe`
	}
	return "powershell.exe"
}

func toastLaunchURL(sessionID string) string {
	if sessionID == "" {
		return toastOpenURL
	}
	return toastOpenURL + "?session=" + url.QueryEscape(sessionID)
}

func buildToastScript(headline, body, launchURL string) string {
	return strings.Join([]string{
		"$ErrorActionPreference = 'Stop'",
		"try {",
		"  [Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime] | Out-Null",
		"  $template = [Windows.UI.Notifications.ToastNotificationManager]::GetTemplateContent([Windows.UI.Notifications.ToastTemplateType]::ToastText02)",
		"  $texts = $template.GetElementsByTagName(\"text\")",
		"  $texts.Item(0).AppendChild($template.CreateTextNode('" + psLiteral(headline) + "')) | Out-Null",
		"  $texts.Item(1).AppendChild($template.CreateTextNode('" + psLiteral(body) + "')) | Out-Null",
		"  $template.DocumentElement.SetAttribute('launch', '" + psLiteral(launchURL) + "')",
		"  $template.DocumentElement.SetAttribute('activationType', 'protocol')",
		"  $toast = [Windows.UI.Notifications.ToastNotification]::new($template)",
		"  [Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier('" + toastAppID + "').Show($toast)",
		"  exit 0",
		"} catch {",
		"  [Console]::Error.WriteLine($_.Exception.Message)",
		"  exit 1",
		"}",
	}, "\r\n")
}

func encodePowerShellCommand(script string) string {
	encoded := utf16.Encode([]rune(script))
	buf := make([]byte, len(encoded)*2)
	for i, v := range encoded {
		binary.LittleEndian.PutUint16(buf[i*2:], v)
	}
	return base64.StdEncoding.EncodeToString(buf)
}

func showToast(headline, body, launchURL string) {
	script := buildToastScript(toastText(headline), toastText(body), launchURL)
	encoded := encodePowerShellCommand(script)
	cmd := exec.Command(powershellExecutable(),
		"-NoProfile",
		"-NonInteractive",
		"-WindowStyle", "Hidden",
		"-EncodedCommand", encoded,
	)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		HideWindow:    true,
		CreationFlags: windows.CREATE_NO_WINDOW,
	}
	if err := cmd.Start(); err != nil {
		slog.Warn("desktop: notification launcher failed", "err", err)
		return
	}
	go func() {
		if err := cmd.Wait(); err != nil {
			slog.Warn("desktop: notification failed", "err", err)
		}
	}()
}
