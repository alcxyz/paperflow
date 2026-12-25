package notify

import "github.com/alcxyz/paperflow/internal/powershell"

// toastAppID identifies paperflow to Windows, which shows toasts only for a
// registered application.
const toastAppID = "alcxyz.paperflow"

// maxToastText bounds each text in characters. Windows rejects a toast over
// 5 KB, which the file names of a large batch exceed, and shows only a few lines.
const maxToastText = 400

// toastScript registers paperflow for the current user and shows a toast.
const toastScript = `
$null = [Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime]
$null = [Windows.UI.Notifications.ToastNotification, Windows.UI.Notifications, ContentType = WindowsRuntime]
$null = [Windows.Data.Xml.Dom.XmlDocument, Windows.Data.Xml.Dom.XmlDocument, ContentType = WindowsRuntime]
$key = 'HKCU:\Software\Classes\AppUserModelId\' + $env:PAPERFLOW_TOAST_ID
if (-not (Test-Path -LiteralPath $key)) { $null = New-Item -Path $key -Force }
$null = New-ItemProperty -LiteralPath $key -Name DisplayName -Value $env:PAPERFLOW_TOAST_APP -Force
$xml = New-Object Windows.Data.Xml.Dom.XmlDocument
$xml.LoadXml('<toast><visual><binding template=''ToastGeneric''/></visual></toast>')
$binding = $xml.SelectSingleNode('//binding')
foreach ($value in @($env:PAPERFLOW_TOAST_TITLE, $env:PAPERFLOW_TOAST_BODY)) {
  if ($value) {
    $text = $xml.CreateElement('text')
    $null = $text.AppendChild($xml.CreateTextNode($value))
    $null = $binding.AppendChild($text)
  }
}
$toast = New-Object Windows.UI.Notifications.ToastNotification $xml
[Windows.UI.Notifications.ToastNotificationManager]::CreateToastNotifier($env:PAPERFLOW_TOAST_ID).Show($toast)
`

// sendNotification sends a toast notification using Windows PowerShell.
func sendNotification(appName, title, body string) error {
	_, err := powershell.Run(toastScript,
		"PAPERFLOW_TOAST_ID="+toastAppID,
		"PAPERFLOW_TOAST_APP="+appName,
		"PAPERFLOW_TOAST_TITLE="+shorten(title),
		"PAPERFLOW_TOAST_BODY="+shorten(body),
	)
	return err
}

// shorten cuts text to maxToastText characters.
func shorten(text string) string {
	runes := []rune(text)
	if len(runes) <= maxToastText {
		return text
	}
	return string(runes[:maxToastText-3]) + "..."
}
