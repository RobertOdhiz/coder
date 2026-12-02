# Install coder on Windows.
#
#   irm https://raw.githubusercontent.com/RobertOdhiz/coder/main/install.ps1 | iex
#
# Every release's checksums.txt is signed with the coder release key, whose
# public half is pinned below. Nothing is installed unless the signature
# verifies AND the archive matches its signed checksum, so an altered
# download, mirror or release is refused.
#
# Environment:
#   CODER_INSTALL_DIR   where to put coder.exe (default: %LOCALAPPDATA%\Programs\coder)
#   CODER_VERSION       release tag to install, e.g. v0.2.0 (default: latest)
#   CODER_DOWNLOAD_URL  https:// mirror holding the release files (verified all the same)
#
# Everything runs inside a script block invoked on the last line, so a
# download cut off part-way runs nothing.

& {
$ErrorActionPreference = 'Stop'
Set-StrictMode -Version Latest

# BEGIN CODER PUBLIC KEY (P-256 X||Y; do not edit by hand, see scripts/rotate-signing-key.sh)
$CoderPublicKeyXY = 'f947b65f57dd5ec7b8fc1a7eb66827d265c61f98807142993950b54721b6d8d36f8d714340689e6d7d16456d08c69e4a15f4203d0d4bf6f57c3108b3a9b8603c'
# END CODER PUBLIC KEY

# TLS 1.2+ only (Windows PowerShell 5.1 may default to older protocols).
[Net.ServicePointManager]::SecurityProtocol = [Net.SecurityProtocolType]::Tls12 -bor [Net.ServicePointManager]::SecurityProtocol

function HexToBytes([string]$hex) {
    $b = New-Object byte[] ($hex.Length / 2)
    for ($i = 0; $i -lt $b.Length; $i++) { $b[$i] = [Convert]::ToByte($hex.Substring(2 * $i, 2), 16) }
    return ,$b
}

# OpenSSL writes ECDSA signatures in ASN.1 DER; Windows CNG wants r||s.
function DerToP1363([byte[]]$der) {
    if ($der[0] -ne 0x30) { throw 'malformed signature' }
    $i = 2
    if ($der[1] -band 0x80) { $i = 2 + ($der[1] -band 0x7f) }
    $out = New-Object byte[] 64
    foreach ($half in 0, 1) {
        if ($der[$i] -ne 0x02) { throw 'malformed signature' }
        $len = $der[$i + 1]
        $start = $i + 2
        $n = $der[$start..($start + $len - 1)]
        $n = @($n | Select-Object -Skip ([Math]::Max(0, $n.Count - 32)))
        [Array]::Copy([byte[]]$n, 0, $out, $half * 32 + (32 - $n.Count), $n.Count)
        $i = $start + $len
    }
    return ,$out
}

function Test-CoderSignature([byte[]]$data, [byte[]]$sigDer) {
    # BCRYPT_ECCKEY_BLOB: "ECS1" magic, key size 32, then X and Y.
    $blob = [byte[]](0x45, 0x43, 0x53, 0x31, 0x20, 0, 0, 0) + (HexToBytes $CoderPublicKeyXY)
    $key = [Security.Cryptography.CngKey]::Import($blob, [Security.Cryptography.CngKeyBlobFormat]::EccPublicBlob)
    $ecdsa = New-Object Security.Cryptography.ECDsaCng($key)
    try {
        return $ecdsa.VerifyData($data, (DerToP1363 $sigDer), [Security.Cryptography.HashAlgorithmName]::SHA256)
    } finally {
        $ecdsa.Dispose(); $key.Dispose()
    }
}

$Repo = 'RobertOdhiz/coder'
$InstallDir = if ($env:CODER_INSTALL_DIR) { $env:CODER_INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA 'Programs\coder' }
$Version = if ($env:CODER_VERSION) { $env:CODER_VERSION } else { 'latest' }
if ($Version -ne 'latest' -and $Version -notmatch '^v\d+\.\d+\.\d+(-[0-9A-Za-z.]+)?$') {
    throw "invalid CODER_VERSION: $Version (expected e.g. v0.2.0)"
}

$arch = switch ($env:PROCESSOR_ARCHITECTURE) {
    'AMD64' { 'amd64' }
    'ARM64' { 'arm64' }
    default { throw "unsupported CPU: $env:PROCESSOR_ARCHITECTURE" }
}
if ($env:CODER_DOWNLOAD_URL) {
    if ($env:CODER_DOWNLOAD_URL -notmatch '^https://') { throw 'CODER_DOWNLOAD_URL must be an https:// URL' }
    $base = $env:CODER_DOWNLOAD_URL.TrimEnd('/')
} elseif ($Version -eq 'latest') {
    $base = "https://github.com/$Repo/releases/latest/download"
} else {
    $base = "https://github.com/$Repo/releases/download/$Version"
}
$archive = "coder_windows_$arch.zip"

# Colour, step marks and the banner only in an interactive console: piped
# output and CI logs stay plain. NO_COLOR turns it off too.
$fancy = -not [Console]::IsOutputRedirected -and -not $env:NO_COLOR
$oldEncoding = [Console]::OutputEncoding
if ($fancy) {
    [Console]::OutputEncoding = [Text.Encoding]::UTF8
    Write-Host ''
    Write-Host '  ' -NoNewline; Write-Host ([char]0x25C6 + ' coder') -ForegroundColor Cyan -NoNewline; Write-Host ' installer' -ForegroundColor DarkGray
    Write-Host ''
}
function Write-Step($text) {
    if ($fancy) { Write-Host '  ' -NoNewline; Write-Host ([char]0x2713) -ForegroundColor Green -NoNewline; Write-Host " $text" }
    else { Write-Host $text }
}

$tmp = Join-Path ([IO.Path]::GetTempPath()) ([Guid]::NewGuid())
New-Item -ItemType Directory -Path $tmp | Out-Null
try {
    Write-Host "$(if ($fancy) { '  ' })downloading $archive"
    # Invoke-WebRequest shows its own progress bar in a console.
    Invoke-WebRequest "$base/$archive" -OutFile "$tmp\$archive" -UseBasicParsing
    if ($fancy) { Write-Step ("downloaded $archive ({0:N1} MB)" -f ((Get-Item "$tmp\$archive").Length / 1MB)) }
    Invoke-WebRequest "$base/checksums.txt" -OutFile "$tmp\checksums.txt" -UseBasicParsing
    try {
        Invoke-WebRequest "$base/checksums.txt.sig" -OutFile "$tmp\checksums.txt.sig" -UseBasicParsing
    } catch {
        throw 'could not download checksums.txt.sig; refusing to install an unsigned release'
    }

    # 1. The checksums must be signed by the coder release key.
    $sums = [IO.File]::ReadAllBytes("$tmp\checksums.txt")
    $sig = [IO.File]::ReadAllBytes("$tmp\checksums.txt.sig")
    if (-not (Test-CoderSignature $sums $sig)) {
        throw 'signature verification FAILED: checksums.txt was not signed by the coder release key. Nothing was installed.'
    }

    # 2. The archive must match its signed checksum.
    $expected = $null
    foreach ($l in [Text.Encoding]::UTF8.GetString($sums) -split "`n") {
        if ($l.Trim() -match '^([0-9a-f]{64})\s+\*?(\S+)$' -and $Matches[2] -eq $archive) { $expected = $Matches[1] }
    }
    if (-not $expected) { throw "$archive is not listed in the signed checksums" }
    $actual = (Get-FileHash "$tmp\$archive" -Algorithm SHA256).Hash.ToLower()
    if ($expected -ne $actual) { throw "checksum mismatch for ${archive}: the download was altered or corrupted. Nothing was installed." }
    if ($fancy) { Write-Step 'signature verified (coder release key)'; Write-Step 'checksum matches' }
    else { Write-Host 'signature and checksum verified' }

    # 3. Extract only coder.exe and install it.
    Add-Type -AssemblyName System.IO.Compression.FileSystem
    $zip = [IO.Compression.ZipFile]::OpenRead("$tmp\$archive")
    try {
        $entry = $zip.Entries | Where-Object { $_.FullName -eq 'coder.exe' } | Select-Object -First 1
        if (-not $entry) { throw "coder.exe missing from $archive" }
        [IO.Compression.ZipFileExtensions]::ExtractToFile($entry, "$tmp\coder.exe", $true)
    } finally {
        $zip.Dispose()
    }
    New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
    Copy-Item "$tmp\coder.exe" (Join-Path $InstallDir 'coder.exe') -Force
} finally {
    Remove-Item $tmp -Recurse -Force -ErrorAction SilentlyContinue
}

if ($fancy) {
    Write-Step "installed to $InstallDir\coder.exe"
    $version = ''
    try { $version = ((& (Join-Path $InstallDir 'coder.exe') -version) -split ' ')[1] } catch {}
    if ($version -match '^\d') { $version = "v$version" }
    Write-Host ''
    $logo = @(
        '   ######  ######  ######  ####### ###### ',
        '  ##      ##    ## ##   ## ##      ##   ##',
        '  ##      ##    ## ##   ## #####   ###### ',
        '  ##      ##    ## ##   ## ##      ##   ##',
        '   ######  ######  ######  ####### ##   ##')
    $colors = @('Cyan', 'Cyan', 'DarkCyan', 'DarkCyan', 'DarkCyan')
    # Drawn with '#' and swapped for full blocks here, so this file stays ASCII.
    for ($i = 0; $i -lt $logo.Count; $i++) { Write-Host ($logo[$i].Replace('#', [string][char]0x2588)) -ForegroundColor $colors[$i]; Start-Sleep -Milliseconds 40 }
    Write-Host ''
    Write-Host "  coder $version is installed." -NoNewline; Write-Host ' A local coding agent that checks its own work.' -ForegroundColor DarkGray
    Write-Host ''
    Write-Host '  Start it in a project:  ' -NoNewline; Write-Host 'cd your-project; coder' -ForegroundColor Cyan
    Write-Host ''
    Write-Host '  update later with: coder -update (verified the same way)' -ForegroundColor DarkGray
    [Console]::OutputEncoding = $oldEncoding
} else {
    Write-Host "installed coder to $InstallDir\coder.exe"
    Write-Host 'update later with: coder -update (verified the same way)'
}

$userPath = [Environment]::GetEnvironmentVariable('Path', 'User')
if (($userPath -split ';') -notcontains $InstallDir) {
    [Environment]::SetEnvironmentVariable('Path', "$userPath;$InstallDir", 'User')
    Write-Host "added $InstallDir to your PATH (open a new terminal to use it)"
}

if (-not (Get-Command ollama -ErrorAction SilentlyContinue)) {
    Write-Host ''
    Write-Host 'coder needs Ollama to run models locally: https://ollama.com/download'
    Write-Host 'then pull a model, for example: ollama pull qwen2.5-coder:7b'
}
}
