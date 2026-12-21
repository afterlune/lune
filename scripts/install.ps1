$ErrorActionPreference = 'Stop'

$workspaceRoot = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$sourceDirectory = Join-Path $workspaceRoot 'bin'
$sourceApp = Join-Path $sourceDirectory 'lune.exe'
$sourceHelper = Join-Path $sourceDirectory 'lune-sandbox.exe'

foreach ($sourcePath in @($sourceApp, $sourceHelper)) {
	if (-not (Test-Path -LiteralPath $sourcePath -PathType Leaf)) {
		throw "Missing build output: $sourcePath. Run scripts/build.ps1 first."
	}
}

if ([string]::IsNullOrWhiteSpace($env:LOCALAPPDATA)) {
	throw 'LOCALAPPDATA is not set; cannot choose a per-user install directory.'
}
if ([string]::IsNullOrWhiteSpace($env:USERPROFILE)) {
	throw 'USERPROFILE is not set; cannot choose a per-user config directory.'
}

$installDirectory = Join-Path $env:LOCALAPPDATA 'Programs\lune\bin'
$configDirectory = Join-Path $env:USERPROFILE '.lune'
$configPath = Join-Path $configDirectory 'config.json'

New-Item -ItemType Directory -Path $installDirectory -Force | Out-Null
Copy-Item -LiteralPath $sourceApp -Destination (Join-Path $installDirectory 'lune.exe') -Force
Copy-Item -LiteralPath $sourceHelper -Destination (Join-Path $installDirectory 'lune-sandbox.exe') -Force

# Install engram (Persistent memory for AI coding agents via MCP)
$engramInstalled = $false
try {
	Write-Output "Installing / updating engram via 'go install github.com/Gentleman-Programming/engram/v3/cmd/engram@latest'..."
	& go install -trimpath github.com/Gentleman-Programming/engram/v3/cmd/engram@latest
	if ($LASTEXITCODE -eq 0) {
		$goBin = (go env GOBIN).Trim()
		$goPath = (go env GOPATH).Trim()
		$candidates = @()
		if (-not [string]::IsNullOrWhiteSpace($goBin)) {
			$candidates += (Join-Path $goBin 'engram.exe')
		}
		if (-not [string]::IsNullOrWhiteSpace($goPath)) {
			$candidates += (Join-Path $goPath 'bin\engram.exe')
		}
		$candidates += (Join-Path $env:USERPROFILE 'go\bin\engram.exe')

		foreach ($candidate in $candidates) {
			if (Test-Path -LiteralPath $candidate -PathType Leaf) {
				Copy-Item -LiteralPath $candidate -Destination (Join-Path $installDirectory 'engram.exe') -Force
				$engramInstalled = $true
				Write-Output "Installed engram.exe to $installDirectory"
				break
			}
		}
	}
} catch {
	Write-Warning "Could not build/install engram: $_"
}

if (-not (Test-Path -LiteralPath $configPath)) {
	if (-not [string]::IsNullOrWhiteSpace($env:APPDATA)) {
		$legacyConfig = Join-Path $env:APPDATA 'lune'
		foreach ($legacyEntry in @('config.json', 'settings.db', 'logs', 'model-credentials')) {
			$legacyTarget = Join-Path $legacyConfig $legacyEntry
			if (Test-Path -LiteralPath $legacyTarget) {
				throw "Legacy user data found at $legacyTarget; Lune now uses $configDirectory and legacy locations are not supported or migrated. Remove or archive $legacyConfig before installing."
			}
		}
	}
	New-Item -ItemType Directory -Path $configDirectory -Force | Out-Null
	[IO.File]::Copy((Join-Path $workspaceRoot 'config.example.json'), $configPath)
}

$normalizedInstallDirectory = [System.IO.Path]::GetFullPath($installDirectory).TrimEnd([char]'\')
$userPathValue = [Environment]::GetEnvironmentVariable('Path', 'User')
$userPathEntries = @()
if (-not [string]::IsNullOrWhiteSpace($userPathValue)) {
	$userPathEntries = @($userPathValue -split ';' | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
}
$userPathContainsInstallDirectory = $false
foreach ($entry in $userPathEntries) {
	$expandedEntry = [Environment]::ExpandEnvironmentVariables($entry.Trim()).TrimEnd([char]'\')
	if ([string]::Equals($expandedEntry, $normalizedInstallDirectory, [StringComparison]::OrdinalIgnoreCase)) {
		$userPathContainsInstallDirectory = $true
		break
	}
}
if (-not $userPathContainsInstallDirectory) {
	$userPathEntries += $normalizedInstallDirectory
	[Environment]::SetEnvironmentVariable('Path', ($userPathEntries -join ';'), 'User')
}

$processPathEntries = @($env:Path -split ';' | Where-Object { -not [string]::IsNullOrWhiteSpace($_) })
$processPathContainsInstallDirectory = $false
foreach ($entry in $processPathEntries) {
	$expandedEntry = [Environment]::ExpandEnvironmentVariables($entry.Trim()).TrimEnd([char]'\')
	if ([string]::Equals($expandedEntry, $normalizedInstallDirectory, [StringComparison]::OrdinalIgnoreCase)) {
		$processPathContainsInstallDirectory = $true
		break
	}
}
if (-not $processPathContainsInstallDirectory) {
	$env:Path = (($processPathEntries + $normalizedInstallDirectory) -join ';')
}

if ($engramInstalled) {
	Write-Output "Installed lune.exe, lune-sandbox.exe, and engram.exe to $installDirectory"
} else {
	Write-Output "Installed lune.exe and lune-sandbox.exe to $installDirectory"
}
Write-Output "User config: $configPath"
