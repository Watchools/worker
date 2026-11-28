<#
.SYNOPSIS
Install the Watchools Worker as a Windows service.

.DESCRIPTION
Downloads the Watchools Worker release for Windows, checks it against the
release's checksums.txt and runs its install command, which copies the binary
to %ProgramFiles%\Watchools Worker and registers the service. Running it again
upgrades in place and keeps the installed cloud and roots unless -Cloud or
-Root is given. A fresh install without -Root asks for a media folder. Roots
are local paths or UNC paths (\\nas\media): a service does not see mapped drive
letters.

  irm https://watchools.com/worker/install.ps1 | iex
  & ([scriptblock]::Create((irm https://watchools.com/worker/install.ps1))) -Root D:\Media
#>
param(
    # Release to download, e.g. v1.2.0 (default latest).
    [string] $Version = 'latest',
    # Media folder the worker may index, repeatable as -Root D:\Movies, \\nas\tv
    # (or one value joined by |).
    [string[]] $Root = @(),
    [string] $Cloud = '',
    [string] $Name = '',
    [switch] $Yes,
    [switch] $Uninstall,
    # With -Uninstall, delete the state (pairing, index) too.
    [switch] $Purge,
    [switch] $DryRun
)

$ErrorActionPreference = 'Stop'
$ProgressPreference = 'SilentlyContinue'

$repo = 'Watchools/worker'
$asset = 'watchools-worker-windows-amd64.exe'

function Assert-Tag([string] $tag) {
    if ($tag -notmatch '^[A-Za-z0-9._-]+$') {
        throw "not a release tag: $tag"
    }
}

function Test-Administrator {
    $identity = [Security.Principal.WindowsIdentity]::GetCurrent()

    return ([Security.Principal.WindowsPrincipal] $identity).IsInRole(
        [Security.Principal.WindowsBuiltInRole]::Administrator
    )
}

# Quote one argument for the command line of the elevated PowerShell, doubling
# the backslashes in front of a quote and at the end (D:\ stays D:\).
function ConvertTo-Argument([string] $value) {
    return '"' + (($value -replace '(\\*)"', '$1$1\"') -replace '(\\+)$', '$1$1') + '"'
}

# The script's own parameters again, for the elevated copy of this script.
# -File binds one string per parameter, so a list (the roots) travels joined by
# |, which no Windows path contains, and is split again on arrival.
function Get-ForwardedArguments([Collections.IDictionary] $bound) {
    $forwarded = @()

    foreach ($entry in $bound.GetEnumerator()) {
        if ($entry.Value -is [switch]) {
            if ($entry.Value) {
                $forwarded += "-$($entry.Key)"
            }

            continue
        }

        $forwarded += "-$($entry.Key)"
        $forwarded += ConvertTo-Argument ((@($entry.Value) | ForEach-Object { [string] $_ }) -join '|')
    }

    return $forwarded
}

# A root without the trailing backslash, which would escape the closing quote
# of a quoted argument; a drive root keeps its one backslash (D:\).
function Format-Root([string] $dir) {
    $dir = $dir.Trim()

    if ($dir -match '^[A-Za-z]:[\\/]+$') {
        return $dir.Substring(0, 2) + '\'
    }

    return $dir.TrimEnd([char[]] '\/')
}

# Every -Root item, split on | (see Get-ForwardedArguments) and trimmed.
function Get-Roots([string[]] $given) {
    $roots = @()

    foreach ($item in $given) {
        foreach ($part in ([string] $item -split '\|')) {
            $dir = Format-Root $part

            if ($dir) {
                $roots += $dir
            }
        }
    }

    return $roots
}

function Test-WorkerInstalled {
    return [bool] (Get-Service -Name 'WatchoolsWorker' -ErrorAction SilentlyContinue)
}

# A fresh install has no default media folder on Windows, so ask for one.
function Read-Root {
    if ($Yes) {
        throw 'a fresh install needs a media folder: pass -Root D:\Media (or a share such as \\server\share)'
    }

    $answer = Read-Host 'Media folder for the worker (a local path such as D:\Media, or a share such as \\server\share)'
    $roots = Get-Roots @($answer)

    if ($roots.Count -eq 0) {
        throw 'no media folder given; run this again with -Root D:\Media'
    }

    return $roots
}

# Pin "latest" to one tag, so the binary and checksums.txt come from the same release.
function Resolve-Tag {
    if ($Version -ne 'latest') {
        return $Version
    }

    $release = Invoke-RestMethod -UseBasicParsing -Uri "https://api.github.com/repos/$repo/releases/latest"
    $tag = [string] $release.tag_name
    Assert-Tag $tag

    return $tag
}

# Download the release binary into $directory and fail unless its sha256 is the listed one.
function Get-VerifiedWorker([string] $tag, [string] $directory) {
    $base = "https://github.com/$repo/releases/download/$tag"
    $exe = Join-Path $directory 'watchools-worker.exe'
    $sums = Join-Path $directory 'checksums.txt'

    Write-Host "Downloading $base/$asset"
    Invoke-WebRequest -UseBasicParsing -Uri "$base/$asset" -OutFile $exe
    Invoke-WebRequest -UseBasicParsing -Uri "$base/checksums.txt" -OutFile $sums

    $want = $null

    foreach ($line in Get-Content -LiteralPath $sums) {
        $fields = $line -split '\s+'

        if ($fields.Count -ge 2 -and $fields[1].TrimStart('*') -eq $asset) {
            $want = $fields[0].ToLowerInvariant()
            break
        }
    }

    if (-not $want) {
        throw "checksums.txt of $tag does not list $asset"
    }

    $got = (Get-FileHash -Algorithm SHA256 -LiteralPath $exe).Hash.ToLowerInvariant()

    if ($got -ne $want) {
        throw "checksum mismatch for ${asset}: expected $want, got $got"
    }

    return $exe
}

function Get-WorkerArguments {
    if ($Uninstall) {
        $arguments = @('uninstall')

        if ($Purge) {
            $arguments += '--purge'
        }
    } else {
        $arguments = @('install')

        foreach ($dir in $Root) {
            $arguments += @('--root', $dir)
        }

        if ($Cloud) {
            $arguments += @('--cloud', $Cloud)
        }

        if ($Name) {
            $arguments += @('--name', $Name)
        }

        if ($DryRun) {
            $arguments += '--dry-run'
        }
    }

    if ($Yes) {
        $arguments += '--yes'
    }

    return $arguments
}

# 1. Settle every input before anything is downloaded.
Assert-Tag $Version

if ($Purge -and -not $Uninstall) {
    throw '-Purge only goes with -Uninstall'
}

if (-not [Environment]::Is64BitOperatingSystem) {
    throw 'the Watchools Worker needs 64-bit Windows'
}

$Root = Get-Roots $Root

if (-not $Uninstall -and $Root.Count -eq 0 -and -not (Test-WorkerInstalled)) {
    $Root = Read-Root
}

# The elevated copy gets the settled roots, the asked one included.
if ($Root.Count -gt 0) {
    $PSBoundParameters['Root'] = $Root
}

$workerArguments = Get-WorkerArguments

if ($Uninstall -and $DryRun) {
    Write-Host "Dry run: would run watchools-worker $($workerArguments -join ' ')"
    return
}

# 2. The service needs an Administrator; a script file can relaunch itself
# elevated, a piped one (irm | iex) has no file to relaunch.
if (-not $DryRun -and -not (Test-Administrator)) {
    if (-not $PSCommandPath) {
        throw 'installing the service needs an Administrator: open PowerShell as Administrator and run this again'
    }

    $elevated = @(
        '-NoProfile',
        '-ExecutionPolicy', 'Bypass',
        '-NoExit',
        '-File', (ConvertTo-Argument $PSCommandPath)
    ) + (Get-ForwardedArguments $PSBoundParameters)

    Start-Process -FilePath 'powershell.exe' -Verb RunAs -ArgumentList $elevated
    Write-Host 'Continuing in the Administrator window.'
    return
}

# 3. Download into a directory removed whatever happens, then hand over to the binary.
$directory = Join-Path ([IO.Path]::GetTempPath()) ('watchools-worker-' + [Guid]::NewGuid().ToString('N'))
New-Item -ItemType Directory -Path $directory | Out-Null

try {
    $exe = Get-VerifiedWorker (Resolve-Tag) $directory

    & $exe @workerArguments

    if ($LASTEXITCODE -ne 0) {
        throw "watchools-worker $($workerArguments[0]) failed with exit code $LASTEXITCODE"
    }
} finally {
    Remove-Item -LiteralPath $directory -Recurse -Force
}
