$ErrorActionPreference = 'Stop'

$workspaceRoot = (Resolve-Path -LiteralPath (Join-Path $PSScriptRoot '..')).Path
$outputDirectory = Join-Path $workspaceRoot 'bin'
$helperName = 'lune-sandbox'
$appName = 'lune'
$engramName = 'engram'
if ($env:OS -eq 'Windows_NT') {
	$helperName += '.exe'
	$appName += '.exe'
	$engramName += '.exe'
}
$helperPath = Join-Path $outputDirectory $helperName
$appPath = Join-Path $outputDirectory $appName
$engramPath = Join-Path $outputDirectory $engramName
$linuxOutputDirectory = $outputDirectory
$engramVersion = (Get-Content -Raw -LiteralPath (Join-Path $PSScriptRoot 'engram.version')).Trim()
if ([string]::IsNullOrWhiteSpace($engramVersion)) {
	throw 'Missing Engram version in scripts/engram.version.'
}

$originalGoos = $env:GOOS
$originalGoarch = $env:GOARCH
$originalCgoEnabled = $env:CGO_ENABLED
$originalGowork = $env:GOWORK

New-Item -ItemType Directory -Path $outputDirectory -Force | Out-Null
Push-Location $workspaceRoot
try {
	$env:GOWORK = Join-Path $workspaceRoot 'go.work'
	$webTags = @()
	if ($env:LUNE_EMBED_WEB -eq '1') {
		Push-Location (Join-Path $workspaceRoot 'desktop')
		try {
			& npm ci --ignore-scripts
			if ($LASTEXITCODE -ne 0) { throw 'Could not install Web dependencies.' }
			& npm run build:web
			if ($LASTEXITCODE -ne 0) { throw 'Could not build Web assets.' }
			& node scripts/embed-web.mjs
			if ($LASTEXITCODE -ne 0) { throw 'Could not stage Web assets.' }
		}
		finally { Pop-Location }
		$webTags = @('-tags', 'lune_web')
	}
	$ldflags = '-s -w'
	$engramBuildVersion = $engramVersion
	if ($engramBuildVersion.StartsWith('v')) { $engramBuildVersion = $engramBuildVersion.Substring(1) }
	$engramLdflags = "$ldflags -X main.version=$engramBuildVersion"
	& go build -trimpath -ldflags $ldflags -o $helperPath github.com/afterlune/lune/app/extensions/sandbox/cmd/lune-sandbox
	if ($LASTEXITCODE -ne 0) { throw 'Could not build lune-sandbox.' }

	& go build -trimpath @webTags -ldflags $ldflags -o $appPath ./app/cmd
	if ($LASTEXITCODE -ne 0) { throw 'Could not build lune.' }

	$env:GOWORK = 'off'
	$engramModule = 'github.com/Gentleman-Programming/engram/v3'
	$engramSourceOutput = & go mod download -json "$engramModule@$engramVersion"
	if ($LASTEXITCODE -ne 0) {
		throw "Could not download Engram $engramVersion."
	}
	$engramSource = ($engramSourceOutput | Out-String | ConvertFrom-Json).Dir
	if ([string]::IsNullOrWhiteSpace($engramSource) -or !(Test-Path -LiteralPath (Join-Path $engramSource 'cmd/engram') -PathType Container)) {
		throw "Engram $engramVersion has no module source directory."
	}
	Push-Location $engramSource
	try {
		& go build -trimpath -ldflags $engramLdflags -o $engramPath ./cmd/engram
		if ($LASTEXITCODE -ne 0) { throw 'Could not build engram.' }

		$env:CGO_ENABLED = '0'
		foreach ($linuxArchitecture in @('amd64', 'arm64')) {
			$env:GOOS = 'linux'
			$env:GOARCH = $linuxArchitecture
			$targetDirectory = Join-Path $linuxOutputDirectory "linux-$linuxArchitecture"
			New-Item -ItemType Directory -Path $targetDirectory -Force | Out-Null
			& go build -trimpath -ldflags $engramLdflags -o (Join-Path $targetDirectory 'engram') ./cmd/engram
			if ($LASTEXITCODE -ne 0) { throw "Could not build Linux engram ($linuxArchitecture)." }
		}
	}
	finally { Pop-Location }

	$env:GOWORK = Join-Path $workspaceRoot 'go.work'
	$env:CGO_ENABLED = '0'
	foreach ($linuxArchitecture in @('amd64', 'arm64')) {
		$env:GOOS = 'linux'
		$env:GOARCH = $linuxArchitecture
		$targetDirectory = Join-Path $linuxOutputDirectory "linux-$linuxArchitecture"
		New-Item -ItemType Directory -Path $targetDirectory -Force | Out-Null

		& go build -trimpath -ldflags $ldflags -o (Join-Path $targetDirectory 'lune-sandbox') github.com/afterlune/lune/app/extensions/sandbox/cmd/lune-sandbox
		if ($LASTEXITCODE -ne 0) { throw "Could not build Linux lune-sandbox ($linuxArchitecture)." }

		& go build -trimpath @webTags -ldflags $ldflags -o (Join-Path $targetDirectory 'lune') ./app/cmd
		if ($LASTEXITCODE -ne 0) { throw "Could not build Linux lune ($linuxArchitecture)." }
	}

	Write-Output "Built $appPath, $helperPath, $engramPath, and Linux amd64/arm64 binaries under $linuxOutputDirectory."
}
finally {
	if ($null -eq $originalGoos) { Remove-Item Env:GOOS -ErrorAction SilentlyContinue } else { $env:GOOS = $originalGoos }
	if ($null -eq $originalGoarch) { Remove-Item Env:GOARCH -ErrorAction SilentlyContinue } else { $env:GOARCH = $originalGoarch }
	if ($null -eq $originalCgoEnabled) { Remove-Item Env:CGO_ENABLED -ErrorAction SilentlyContinue } else { $env:CGO_ENABLED = $originalCgoEnabled }
	if ($null -eq $originalGowork) { Remove-Item Env:GOWORK -ErrorAction SilentlyContinue } else { $env:GOWORK = $originalGowork }
	Pop-Location
}
