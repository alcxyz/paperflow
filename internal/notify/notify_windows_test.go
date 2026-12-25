package notify

import (
	"strings"
	"testing"

	"github.com/alcxyz/paperflow/internal/powershell"
)

// historyScript prints the texts of paperflow's toasts in the notification
// center.
const historyScript = `
$null = [Windows.UI.Notifications.ToastNotificationManager, Windows.UI.Notifications, ContentType = WindowsRuntime]
foreach ($toast in [Windows.UI.Notifications.ToastNotificationManager]::History.GetHistory($env:PAPERFLOW_TOAST_ID)) {
  foreach ($text in $toast.Content.GetElementsByTagName('text')) { $text.InnerText }
}
`

// The notification center lists the toast with exactly the given text. Whether
// it appears on a desktop needs a person to look.
func TestSendNotification(t *testing.T) {
	title := "Sorted $(1+1) & <b>'files'</b>"
	body := "\"faktura æøå.pdf\" $env:PATH; exit 3"
	if err := sendNotification("Paperflow", title, body); err != nil {
		t.Fatal(err)
	}
	// Characters that take the most space in a toast.
	long := strings.Repeat("\"æ", 5000)
	if err := sendNotification("Paperflow", "Sorted 5000 files", long); err != nil {
		t.Fatal(err)
	}
	out, err := powershell.Run(historyScript, "PAPERFLOW_TOAST_ID="+toastAppID)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{title, body, "Sorted 5000 files", shorten(long)} {
		if !strings.Contains(out, want) {
			t.Errorf("notification center lacks %q:\n%s", want, out)
		}
	}
}

func TestShorten(t *testing.T) {
	exact := strings.Repeat("æ", maxToastText)
	if got := shorten(exact); got != exact {
		t.Errorf("a text at the limit was changed to %q", got)
	}
	if got, want := shorten(exact+"å"), strings.Repeat("æ", maxToastText-3)+"..."; got != want {
		t.Errorf("shorten = %q, want %q", got, want)
	}
}
