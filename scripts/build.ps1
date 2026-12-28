param(
    [string[]]$Targets = @('windows/amd64'),
    [string]$FFmpegDir = '',
    [switch]$SkipTests
)

$ErrorActionPreference = 'Stop'
$root = (Resolve-Path (Join-Path $PSScriptRoot '..')).Path
Push-Location $root

$prevCGO = $env:CGO_ENABLED
$prevPkg = $env:PKG_CONFIG_PATH
$prevPath = $env:PATH
$prevGoos = $env:GOOS
$prevGoarch = $env:GOARCH

try {
    if ((go env GOHOSTOS).Trim() -ne 'windows') {
        throw 'scripts/build.ps1 must run on Windows (cgo cross-compilation is not supported)'
    }
    $targetList = @()
    foreach ($entry in $Targets) {
        foreach ($part in ($entry -split ',')) {
            $trimmed = $part.Trim().ToLowerInvariant()
            if ($trimmed -ne '') { $targetList += $trimmed }
        }
    }
    if ($targetList.Count -eq 0) { throw 'At least one target is required' }
    foreach ($target in $targetList) {
        if ($target -ne 'windows/amd64') {
            throw "Unsupported local target '$target' (only windows/amd64 can be built on Windows; use scripts/build-linux.sh on Linux)"
        }
    }
    $targetsArg = $targetList -join ','

    if ([string]::IsNullOrWhiteSpace($FFmpegDir)) {
        $FFmpegDir = Join-Path $root 'dev\n7.0.2'
    }
    if (-not (Test-Path -LiteralPath $FFmpegDir)) {
        throw "FFmpeg dev package not found at '$FFmpegDir' (extract FFmpeg n7.0.2 shared build there)"
    }
    $ffmpegRoot = (Resolve-Path -LiteralPath $FFmpegDir).Path
    $ffmpegBin = Join-Path $ffmpegRoot 'bin'

    $dlls = @(
        'avcodec-61.dll',
        'avdevice-61.dll',
        'avfilter-10.dll',
        'avformat-61.dll',
        'avutil-59.dll',
        'swresample-5.dll',
        'swscale-8.dll'
    )
    foreach ($dll in $dlls) {
        if (-not (Test-Path -LiteralPath (Join-Path $ffmpegBin $dll))) {
            throw "FFmpeg runtime DLL '$dll' not found in $ffmpegBin"
        }
    }

    $pkgConfigDir = Join-Path $ffmpegRoot 'lib\pkgconfig'
    if (-not (Test-Path -LiteralPath (Join-Path $pkgConfigDir 'libavcodec.pc'))) {
        New-Item -ItemType Directory -Force -Path $pkgConfigDir | Out-Null
        Copy-Item -Path (Join-Path $PSScriptRoot 'pkgconfig\*.pc') -Destination $pkgConfigDir -Force
    }

    $env:CGO_ENABLED = '1'
    $env:PKG_CONFIG_PATH = $pkgConfigDir
    $env:PATH = "$ffmpegBin;$env:PATH"
    Remove-Item Env:GOOS -ErrorAction SilentlyContinue
    Remove-Item Env:GOARCH -ErrorAction SilentlyContinue

    if (-not $SkipTests) {
        go test -count=1 ./internal/sdk/...
        if ($LASTEXITCODE -ne 0) { throw 'SDK tests failed' }
        $mediaTestOutput = & go test -count=1 -v ./internal/media/... 2>&1
        $mediaTestExit = $LASTEXITCODE
        $mediaTestOutput | Out-Host
        if ($mediaTestExit -ne 0) { throw "Media tests failed (exit $mediaTestExit)" }
        $mediaTestText = ($mediaTestOutput | Out-String)
        if ($mediaTestText -match '--- SKIP: TestMediaServerTranscodeAndExtractRegressions') {
            throw 'Real FFmpeg integration test was skipped; install FFmpeg CLI tools and re-run'
        }
        if ($mediaTestText -notmatch '--- PASS: TestMediaServerTranscodeAndExtractRegressions') {
            throw 'Real FFmpeg integration test did not run'
        }
    }

    $stagingDir = Join-Path $root 'dist\staging'
    $distDir = Join-Path $root 'dist'
    $stageDir = Join-Path $stagingDir 'windows-amd64'
    if (Test-Path -LiteralPath $stageDir) {
        Remove-Item -LiteralPath $stageDir -Recurse -Force
    }
    go run ./cmd/pack -mode stage -manifest manifest.json -staging $stagingDir -dist $distDir -targets $targetsArg
    if ($LASTEXITCODE -ne 0) { throw 'Manifest staging failed' }

    $binPath = Join-Path $stageDir 'media-plugin-ffmpeg.exe'
    go build -trimpath -ldflags '-s -w' -o $binPath .
    if ($LASTEXITCODE -ne 0) { throw 'Go build failed' }

    foreach ($dll in $dlls) {
        Copy-Item -LiteralPath (Join-Path $ffmpegBin $dll) -Destination (Join-Path $stageDir $dll) -Force
    }
    # Copy any additional FFmpeg runtime DLLs shipped in the same bin directory
    # (e.g. GyanD full_build-shared also ships postproc-58.dll, which avfilter-10.dll imports).
    Get-ChildItem -LiteralPath $ffmpegBin -Filter '*.dll' -File | ForEach-Object {
        Copy-Item -LiteralPath $_.FullName -Destination (Join-Path $stageDir $_.Name) -Force
    }

    $licensePath = @(
        (Join-Path $ffmpegRoot 'LICENSE.txt'),
        (Join-Path $ffmpegRoot 'LICENSE')
    ) | Where-Object { Test-Path -LiteralPath $_ } | Select-Object -First 1
    if (-not $licensePath) {
        throw "FFmpeg license file (LICENSE.txt or LICENSE) not found in $ffmpegRoot"
    }
    Copy-Item -LiteralPath $licensePath -Destination (Join-Path $stageDir 'FFMPEG-LICENSE.txt') -Force
    Copy-Item -LiteralPath (Join-Path $PSScriptRoot 'THIRD-PARTY-NOTICES.txt') -Destination (Join-Path $stageDir 'THIRD-PARTY-NOTICES.txt') -Force

    $manifest = Get-Content -LiteralPath (Join-Path $root 'manifest.json') -Raw -Encoding UTF8 | ConvertFrom-Json
    $expectedCheck = "ok plugin=$($manifest.id) version=$($manifest.version) media_protocol=1 transport=grpc/1/mtls"
    $checkOut = & powershell -NoProfile -Command "`$env:PATH='C:\Windows\System32;C:\Windows'; & '$binPath' --check; exit `$LASTEXITCODE"
    if ($LASTEXITCODE -ne 0) {
        throw "Isolated --check failed (exit $LASTEXITCODE): $checkOut"
    }
    $actualCheck = ($checkOut | Out-String).Trim()
    if ($actualCheck -ne $expectedCheck) {
        throw "Isolated --check output mismatch: got '$actualCheck', want '$expectedCheck'"
    }

    go run ./cmd/pack -mode package -manifest manifest.json -staging $stagingDir -dist $distDir -targets $targetsArg
    if ($LASTEXITCODE -ne 0) { throw 'Packaging failed' }
    Write-Host 'Packaged. Generate the full release-assets.json after both platform ZIPs exist (see README).'
} finally {
    $env:CGO_ENABLED = $prevCGO
    if ($null -eq $prevPkg) { Remove-Item Env:PKG_CONFIG_PATH -ErrorAction SilentlyContinue } else { $env:PKG_CONFIG_PATH = $prevPkg }
    $env:PATH = $prevPath
    if ($null -eq $prevGoos) { Remove-Item Env:GOOS -ErrorAction SilentlyContinue } else { $env:GOOS = $prevGoos }
    if ($null -eq $prevGoarch) { Remove-Item Env:GOARCH -ErrorAction SilentlyContinue } else { $env:GOARCH = $prevGoarch }
    Pop-Location
}
