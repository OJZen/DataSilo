[CmdletBinding()]
param(
    [string] $RunDirectory = $PSScriptRoot,
    [string] $Supervisor = (Join-Path $PSScriptRoot 'gateway-supervisor.ps1'),
    [string] $DataDirectory = '',
    [string] $BackupDirectory = '',
    [ValidateRange(1, 65535)][int] $Port = 8791,
    [string] $AppListen = 'auto:8792'
)

$ErrorActionPreference = 'Stop'
$RunDirectory = (Resolve-Path -LiteralPath $RunDirectory).Path
$Supervisor = (Resolve-Path -LiteralPath $Supervisor).Path
if (!$DataDirectory) { $DataDirectory = Join-Path $RunDirectory 'gateway-data' }
if (!$BackupDirectory) { $BackupDirectory = Join-Path $RunDirectory 'gateway-backups' }
$DataDirectory = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($DataDirectory)
$BackupDirectory = $ExecutionContext.SessionState.Path.GetUnresolvedProviderPathFromPSPath($BackupDirectory)
$user = [Security.Principal.WindowsIdentity]::GetCurrent().Name
$powerShell = Join-Path $env:SystemRoot 'System32/WindowsPowerShell/v1.0/powershell.exe'
$launchArguments = '-NoLogo -NoProfile -NonInteractive -WindowStyle Hidden -ExecutionPolicy RemoteSigned -File "{0}" -RunDirectory "{1}" -DataDirectory "{2}" -BackupDirectory "{3}" -Port {4} -AppListen "{5}"' -f `
    $Supervisor, $RunDirectory, $DataDirectory, $BackupDirectory, $Port, $AppListen
$taskName = "ESP Collector Gateway $Port"
$scheduler = New-Object -ComObject 'Schedule.Service'
$scheduler.Connect()
$folder = $scheduler.GetFolder('\')
$tasks = $folder.GetTasks(1)
for ($index = 1; $index -le $tasks.Count; $index++) {
    $task = $tasks.Item($index)
    if ($task.Name -eq $taskName -and $task.Definition.Actions.Item(1).Arguments -notlike ('*-File "' + $Supervisor + '"*')) {
        throw "The existing task '$taskName' points at a different launcher."
    }
}
$action = New-ScheduledTaskAction -Execute $powerShell -Argument $launchArguments -WorkingDirectory $RunDirectory
$trigger = New-ScheduledTaskTrigger -AtLogOn -User $user
$principal = New-ScheduledTaskPrincipal -UserId $user -LogonType Interactive -RunLevel Limited
$options = New-ScheduledTaskSettingsSet -MultipleInstances IgnoreNew -StartWhenAvailable `
    -ExecutionTimeLimit ([TimeSpan]::Zero) -AllowStartIfOnBatteries -DontStopIfGoingOnBatteries
Register-ScheduledTask -TaskName $taskName -Action $action -Trigger $trigger -Principal $principal -Settings $options `
    -Description 'Starts the local ESP monitoring gateway and its scheduled backups at sign-in.' -Force | Out-Null
$folder.GetTask($taskName) | Select-Object Name, State
