package main

import (
	"fmt"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"

	"golang.org/x/sys/windows"

	"github.com/alcxyz/paperflow/internal/config"
	"github.com/alcxyz/paperflow/internal/powershell"
)

// taskPrefix starts the name of the scheduled task. The user name follows,
// because all users of a computer share the task names.
var taskPrefix = "paperflow-"

// findTask sets $task, or leaves it empty when the task does not exist.
const findTask = `
$name = $env:PAPERFLOW_TASK
$task = Get-ScheduledTask -TaskPath '\' | Where-Object TaskName -eq $name
`

// stopTask asks a running paperflow to finish and waits until it has. Its stop
// event exists until then, even if the task was ended or deleted meanwhile. A
// running task without the event has only just started.
const stopTask = `
if ($task) { $null = Disable-ScheduledTask -TaskPath '\' -TaskName $name }
$deadline = (Get-Date).AddSeconds(30)
while ($true) {
  $event = $null
  if ([Threading.EventWaitHandle]::TryOpenExisting($env:PAPERFLOW_STOP_EVENT, [ref]$event)) {
    $null = $event.Set()
    $event.Dispose()
  } elseif (-not $task -or (Get-ScheduledTask -TaskPath '\' -TaskName $name).State -ne 'Running') {
    break
  }
  if ((Get-Date) -gt $deadline) {
    if ($task) { $null = Enable-ScheduledTask -TaskPath '\' -TaskName $name }
    throw 'paperflow is still finishing files, try again later'
  }
  Start-Sleep -Milliseconds 200
}
`

const installScript = findTask + stopTask + `
$null = Register-ScheduledTask -TaskPath '\' -TaskName $name -Xml $env:PAPERFLOW_TASK_XML -Force
Start-ScheduledTask -TaskPath '\' -TaskName $name
`

const uninstallScript = findTask + stopTask + `
if (-not $task) { 'Service is not installed.'; exit }
Unregister-ScheduledTask -TaskPath '\' -TaskName $name -Confirm:$false
'Service uninstalled.'
`

const statusScript = findTask + `
if (-not $task) { 'Service is not installed.'; exit }
$info = $task | Get-ScheduledTaskInfo
'Task:        ' + $name
'State:       ' + $task.State
'Last start:  ' + $info.LastRunTime
# While paperflow runs, this can be the result of a trigger that did nothing.
if ($task.State -ne 'Running') { 'Last result: ' + $info.LastTaskResult }
`

// installTask registers and starts a scheduled task that runs paperflow while
// the user is logged on.
func installTask(exePath string, extraFlags []string) error {
	current, err := user.Current()
	if err != nil {
		return fmt.Errorf("finding the current user: %w", err)
	}
	system, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}

	// A task has no journal, so its log needs a file.
	i := slices.Index(extraFlags, "--log-file")
	if i < 0 {
		i = len(extraFlags)
		extraFlags = append(extraFlags, "--log-file", filepath.Join(config.StateDir(), "paperflow.log"))
	}
	logPath := extraFlags[i+1]

	name := taskName(current)
	extraFlags = append(extraFlags, "--stop-event", stopEventName(name))
	xml := generateTask(current.Uid, filepath.Join(system, "conhost.exe"), exePath, extraFlags)
	if _, err := powershell.Run(installScript, "PAPERFLOW_TASK="+name, "PAPERFLOW_STOP_EVENT="+stopEventName(name), "PAPERFLOW_TASK_XML="+xml); err != nil {
		return fmt.Errorf("installing the scheduled task %s: %w", name, err)
	}

	fmt.Println("Service installed and started.")
	fmt.Printf("  Task: %s\n  Log:  %s\n", name, logPath)
	return nil
}

func uninstallTask() error {
	return runTaskScript("uninstalling", uninstallScript)
}

func showTask() error {
	return runTaskScript("showing", statusScript)
}

func runTaskScript(action, script string) error {
	current, err := user.Current()
	if err != nil {
		return fmt.Errorf("finding the current user: %w", err)
	}
	name := taskName(current)
	out, err := powershell.Run(script, "PAPERFLOW_TASK="+name, "PAPERFLOW_STOP_EVENT="+stopEventName(name))
	if err != nil {
		return fmt.Errorf("%s the scheduled task: %w", action, err)
	}
	fmt.Println(out)
	return nil
}

// taskName returns the name of the user's task. The user name follows the
// computer or domain name in current.Username.
func taskName(current *user.User) string {
	return taskPrefix + current.Username[strings.LastIndex(current.Username, `\`)+1:]
}

// stopEventName returns the name of the event that stops the task's paperflow,
// also from another session of the user, such as a remote one.
func stopEventName(taskName string) string {
	return `Global\` + taskName + "-stop"
}

// generateTask returns the definition of a task that runs paperflow for the
// user with the given SID. It starts at logon. A second trigger starts it again
// within five minutes after a failure; while it runs, that trigger does nothing.
// conhost gives the program a console without a window.
func generateTask(sid, conhost, exePath string, extraFlags []string) string {
	args := []string{"--headless", syscall.EscapeArg(exePath), "watch"}
	for _, f := range extraFlags {
		args = append(args, syscall.EscapeArg(f))
	}

	return fmt.Sprintf(`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">
  <RegistrationInfo>
    <Description>Paperflow document organizer</Description>
  </RegistrationInfo>
  <Triggers>
    <LogonTrigger>
      <UserId>%[1]s</UserId>
    </LogonTrigger>
    <TimeTrigger>
      <Repetition>
        <Interval>PT5M</Interval>
      </Repetition>
      <StartBoundary>2000-01-01T00:00:00</StartBoundary>
    </TimeTrigger>
  </Triggers>
  <Principals>
    <Principal id="User">
      <UserId>%[1]s</UserId>
      <LogonType>InteractiveToken</LogonType>
      <RunLevel>LeastPrivilege</RunLevel>
    </Principal>
  </Principals>
  <Settings>
    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>
    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>
    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>
    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>
  </Settings>
  <Actions Context="User">
    <Exec>
      <Command>%[2]s</Command>
      <Arguments>%[3]s</Arguments>
    </Exec>
  </Actions>
</Task>
`, xmlEscape(sid), xmlEscape(conhost), xmlEscape(strings.Join(args, " ")))
}
