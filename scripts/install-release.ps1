$ErrorActionPreference = 'Stop'

function Add-LuneToPath([string]$Bin) {
    foreach ($scope in @('User', 'Process')) {
        $path = [Environment]::GetEnvironmentVariable('Path', $scope)
        $entries = @($path -split ';' | Where-Object { $_.Trim() })
        $matchingEntries = @($entries | Where-Object {
            [Environment]::ExpandEnvironmentVariables($_.Trim().Trim('"')).TrimEnd([char[]]'\/') -eq $Bin
        })
        if ($matchingEntries.Count -eq 0) {
            [Environment]::SetEnvironmentVariable('Path', ((@($Bin) + $entries) -join ';'), $scope)
        }
    }
}

if ([Environment]::OSVersion.Platform -ne [PlatformID]::Win32NT) {
    throw 'This installer requires Windows. Use install.sh on Linux or macOS.'
}

# CIM reports the CPU architecture even if this PowerShell process is emulated.
$cpu = Get-CimInstance -ClassName Win32_Processor | Select-Object -First 1
if ($null -eq $cpu -or $cpu.Architecture -ne 9) {
    throw 'The current Windows release package requires an x64 PC.'
}
if (-not $env:LOCALAPPDATA -or -not $env:USERPROFILE) {
    throw 'LOCALAPPDATA and USERPROFILE are required for a per-user install.'
}

$releases = 'https://github.com/afterlune/lune/releases'
$bin = Join-Path $env:LOCALAPPDATA 'Programs\lune\bin'
$migrateUserData = $false
$lock = Join-Path $bin '.lune-install.lock'
$stage = Join-Path $bin ('.lune-install-' + [Guid]::NewGuid().ToString('N'))
$configTemp = $null
$changed = @()
$committed = $false
$keepStage = $false

New-Item -ItemType Directory -Path $bin -Force | Out-Null
try {
    New-Item -ItemType Directory -Path $lock -ErrorAction Stop | Out-Null
} catch {
    throw "Cannot acquire $lock. Check for another installer. $($_.Exception.Message)"
}

try {
    New-Item -ItemType Directory -Path $stage | Out-Null
    $checksums = Join-Path $stage 'SHA256SUMS'
    Invoke-WebRequest -UseBasicParsing -Uri "$releases/latest/download/SHA256SUMS" -OutFile $checksums
    $packageEntries = @(Get-Content -LiteralPath $checksums | ForEach-Object {
        $entry = [regex]::Match($_, '^(?<hash>[a-fA-F0-9]{64})\s+(?<archive>lune-(?<version>v[0-9]+\.[0-9]+\.[0-9]+)-windows-amd64\.zip)\s*$')
        if ($entry.Success) { $entry }
    })
    if ($packageEntries.Count -ne 1) {
        throw 'The latest stable release has no unique verified package for Windows x64.'
    }
    $archive = $packageEntries[0].Groups['archive'].Value
    $version = $packageEntries[0].Groups['version'].Value
    $expected = $packageEntries[0].Groups['hash'].Value
    $archivePath = Join-Path $stage $archive
    Invoke-WebRequest -UseBasicParsing -Uri "$releases/download/$version/$archive" -OutFile $archivePath
    if ((Get-FileHash -Algorithm SHA256 -LiteralPath $archivePath).Hash -ne $expected) {
        throw "SHA-256 mismatch for $archive."
    }

    Expand-Archive -LiteralPath $archivePath -DestinationPath $stage
    $files = Join-Path $stage ([IO.Path]::GetFileNameWithoutExtension($archive))
    $binaries = @('lune.exe', 'lune-sandbox.exe')
    foreach ($name in ($binaries + 'config.example.json')) {
        if (-not (Test-Path -LiteralPath (Join-Path $files $name) -PathType Leaf)) {
            throw "Missing file $name in $archive."
        }
    }
    foreach ($name in $binaries) {
        if (Test-Path -LiteralPath (Join-Path $bin $name) -PathType Container) {
            throw "$name in $bin is a directory."
        }
    }

    $layout = Join-Path $files 'user-data-layout'
    if ((Test-Path -LiteralPath $layout -PathType Leaf) -and ([IO.File]::ReadAllText($layout).Trim() -eq 'home-dot-lune')) {
        $configDirectory = Join-Path $env:USERPROFILE '.lune'
        $config = Join-Path $configDirectory 'config.json'
        if ($env:APPDATA -and -not (Test-Path -LiteralPath $config -PathType Leaf)) {
            $legacy = Join-Path $env:APPDATA 'lune'
            foreach ($name in @('config.json', 'settings.db', 'logs', 'model-credentials')) {
                if (Test-Path -LiteralPath (Join-Path $legacy $name)) {
                    $migrateUserData = $true
                    break
                }
            }
        }
    } else {
        if (-not $env:APPDATA) {
            throw 'APPDATA is required by this older release.'
        }
        $configDirectory = Join-Path $env:APPDATA 'lune'
        $config = Join-Path $configDirectory 'config.json'
    }
    if (Test-Path -LiteralPath $config) {
        if (-not (Test-Path -LiteralPath $config -PathType Leaf)) {
            throw "$config is not a file."
        }
    } elseif (-not $migrateUserData) {
        New-Item -ItemType Directory -Path $configDirectory -Force | Out-Null
        $configTemp = Join-Path $configDirectory ('.lune-config-' + [Guid]::NewGuid().ToString('N'))
        [IO.File]::Copy((Join-Path $files 'config.example.json'), $configTemp)
        try {
            [IO.File]::Move($configTemp, $config)
        } catch {
            if (-not (Test-Path -LiteralPath $config -PathType Leaf)) { throw }
        }
    }

    foreach ($name in $binaries) {
        $destination = Join-Path $bin $name
        $source = Join-Path $files $name
        $backup = Join-Path $stage "previous-$name"
        $hadDestination = [IO.File]::Exists($destination)
        $changed = @(@{ Name = $name; HadDestination = $hadDestination }) + $changed
        try {
            if ($hadDestination) {
                [IO.File]::Replace($source, $destination, $backup)
            } else {
                [IO.File]::Move($source, $destination)
            }
        } catch {
            throw "Could not install $destination. Close Lune if it is running and retry. $($_.Exception.Message)"
        }
    }
    $committed = $true
} finally {
    if (-not $committed) {
        foreach ($change in $changed) {
            $name = $change.Name
            $destination = Join-Path $bin $name
            $backup = Join-Path $stage "previous-$name"
            try {
                if ([IO.File]::Exists($backup)) {
                    if ([IO.File]::Exists($destination)) {
                        [IO.File]::Replace($backup, $destination, (Join-Path $stage "failed-$name"))
                    } else {
                        [IO.File]::Move($backup, $destination)
                    }
                } elseif (-not $change.HadDestination) {
                    [IO.File]::Delete($destination)
                }
            } catch {
                $keepStage = $true
                Write-Warning "Could not restore $destination. Backups are in $stage. $($_.Exception.Message)"
            }
        }
    }
    if (-not $keepStage -and (Test-Path -LiteralPath $stage)) {
        Remove-Item -LiteralPath $stage -Recurse -Force -ErrorAction Continue
    }
    if ($configTemp -and (Test-Path -LiteralPath $configTemp)) {
        Remove-Item -LiteralPath $configTemp -Force -ErrorAction Continue
    }
    Remove-Item -LiteralPath $lock -Force -ErrorAction Continue
}

Write-Output "Installed Lune ${version}: $(Join-Path $bin 'lune.exe')"
Write-Output "User configuration: $config"
if ($migrateUserData) {
    Write-Output "Existing Lune data found. Close Lune, then run lune migrate --user-data."
}
try {
    Add-LuneToPath $bin
} catch {
    Write-Warning "Could not update PATH. Add $bin to PATH, or run lune.exe from that directory. $($_.Exception.Message)"
}
