# Install coder on Windows.
#
#   irm https://raw.githubusercontent.com/RobertOdhiz/coder/main/install.ps1 | iex
#
# Environment:
#   CODER_INSTALL_DIR  where to put coder.exe (default: %LOCALAPPDATA%\Programs\coder)
#   CODER_VERSION      release tag to install (default: latest)
#   CODER_DOWNLOAD_URL where the release files are (default: GitHub releases)
$ErrorActionPreference = 'Stop'

$Repo = 'RobertOdhiz/coder'
$InstallDir = if ($env:CODER_INSTALL_DIR) { $env:CODER_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\coder' }
$Version = if ($env:CODER_VERSION) { $env:CODER_VERSION } else { 'latest' }

$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
    'AMD64' { 'amd64' }
    'ARM64' { 'arm64' }
    default { throw "unsupported CPU: $env:PROCESSOR_ARCHITECTURE" }
}
$base = if ($env:CODER_DOWNLOAD_URL) { $env:CODER_DOWNLOAD_URL.TrimEnd('/') } elseif ($Version -eq 'latest') { "https://github.com/$Repo/releases/latest/download" } else { "https://github.com/$Repo/releases/download/$Version" }
$archive = "coder_windows_$arch.zip"

$tmp = Join-Path ([IO.Path]::GetTempPath()) ([Guid]::NewGuid())
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
    Write-Host "downloading $archive"
    Invoke-WebRequest "$base/$archive" -OutFile "$tmp\$archive" -UseBasicParsing
    Invoke-WebRequest "$base/checksums.txt" -OutFile "$tmp\checksums.txt" -UseBasicParsing

    $line = Select-String -Path "$tmp\checksums.txt" -Pattern " $([regex]::Escape($archive))$" | Select-Object -First 1
    if (-not $line) { throw "$archive missing from checksums.txt" }
    $expected = ($line.Line -split ' ')[0]
    $actual = (Get-FileHash "$tmp\$archive" -Algorithm SHA256).Hash.ToLower()
    if ($expected -ne $actual) { throw "checksum mismatch for $archive" }

    Expand-Archive "$tmp\$archive" -DestinationPath $tmp -Force
    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    Copy-Item "$tmp\coder.exe" (Join-Path $InstallDir 'coder.exe') -Force
} finally {
    Remove-Item $tmp -Recurse -Force -ErrorAction SilentlyContinue
}

Write-Host "installed coder to $InstallDir\coder.exe"

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (($userPath -split ';') -notcontains $InstallDir) {
    [Environment]::SetEnvironmentVariable('Path', "$userPath;$InstallDir", 'User')
    Write-Host "added $InstallDir to your PATH (open a new terminal to use it)"
}

if (-not (Get-Command ollama -ErrorAction SilentlyContinue)) {
    Write-Host ""
    Write-Host "coder needs Ollama to run models locally: https://ollama.com/download"
    Write-Host "then pull a model, for example: ollama pull qwen2.5-coder:7b"
}
