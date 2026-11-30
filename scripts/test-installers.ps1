# Tests install.ps1 against fake releases served over HTTPS, as
# scripts/test-installers.sh does for install.sh. Needs openssl and python
# on PATH and admin rights (to trust the test TLS certificate); CI runners
# have all three. Uses a throwaway key, never the real one.
#
#   pwsh scripts/test-installers.ps1 [-Shell powershell]
param([string]$Shell = 'pwsh')
$ErrorActionPreference = 'Stop'

$root = Split-Path -Parent $PSScriptRoot
$w = Join-Path ([IO.Path]::GetTempPath()) ([Guid]::NewGuid())
New-Item -ItemType Directory -Path $w | Out-Null
Push-Location $w
$server = $null
$cert = $null
try {
    openssl ecparam -name prime256v1 -genkey -noout -out key.pem
    openssl ec -in key.pem -pubout -outform DER -out key.der 2>$null
    openssl ecparam -name prime256v1 -genkey -noout -out other.pem
    $der = [IO.File]::ReadAllBytes("$w\key.der")
    $xy = -join ($der[($der.Length - 64)..($der.Length - 1)] | ForEach-Object { $_.ToString('x2') })

    # A copy of install.ps1 pinned to the throwaway key.
    (Get-Content "$root\install.ps1" -Raw) -replace "(?m)^\`$CoderPublicKeyXY = '[0-9a-f]*'", "`$CoderPublicKeyXY = '$xy'" |
        Set-Content "$w\install.ps1" -Encoding UTF8

    $arch = if ($env:PROCESSOR_ARCHITECTURE -eq 'ARM64') { 'arm64' } else { 'amd64' }
    $archive = "coder_windows_$arch.zip"
    New-Item -ItemType Directory -Path "$w\pkg", "$w\rel\good" | Out-Null
    [IO.File]::WriteAllText("$w\pkg\coder.exe", 'coder-test-binary')
    Compress-Archive -Path "$w\pkg\coder.exe" -DestinationPath "$w\rel\good\$archive"
    $hash = (Get-FileHash "$w\rel\good\$archive" -Algorithm SHA256).Hash.ToLower()
    [IO.File]::WriteAllText("$w\rel\good\checksums.txt", "$hash  $archive`n")
    openssl dgst -sha256 -sign key.pem -out rel\good\checksums.txt.sig rel\good\checksums.txt

    foreach ($v in 'tampered-archive', 'tampered-checksums', 'forged-signature', 'no-signature') {
        Copy-Item "$w\rel\good" "$w\rel\$v" -Recurse
    }
    [IO.File]::AppendAllText("$w\rel\tampered-archive\$archive", 'x')
    # Flip the first hex digit (to a different one, whatever it was).
    $flipped = $(if ($hash[0] -eq '0') { '1' } else { '0' }) + $hash.Substring(1)
    if ($flipped -eq $hash) { throw 'test setup: checksums were not changed' }
    [IO.File]::WriteAllText("$w\rel\tampered-checksums\checksums.txt", "$flipped  $archive`n")
    openssl dgst -sha256 -sign other.pem -out rel\forged-signature\checksums.txt.sig rel\forged-signature\checksums.txt
    Remove-Item "$w\rel\no-signature\checksums.txt.sig"

    # Local HTTPS server with a certificate this machine trusts.
    openssl req -x509 -newkey rsa:2048 -nodes -keyout tls.key -out tls.crt -days 1 -subj '/CN=localhost' `
        -addext 'subjectAltName=DNS:localhost,IP:127.0.0.1' 2>$null
    $cert = Import-Certificate -FilePath "$w\tls.crt" -CertStoreLocation Cert:\LocalMachine\Root
    @'
import http.server, ssl, sys, os
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain(sys.argv[2], sys.argv[3])
os.chdir(sys.argv[1])
s = http.server.ThreadingHTTPServer(("127.0.0.1", int(sys.argv[4])), http.server.SimpleHTTPRequestHandler)
s.socket = ctx.wrap_socket(s.socket, server_side=True)
s.serve_forever()
'@ | Set-Content "$w\serve.py"
    $port = 18443
    $server = Start-Process python -ArgumentList "serve.py", "rel", "tls.crt", "tls.key", $port -PassThru -WindowStyle Hidden
    $base = "https://localhost:$port"
    for ($i = 0; $i -lt 50; $i++) {
        try { Invoke-WebRequest "$base/good/checksums.txt" -UseBasicParsing | Out-Null; break } catch { Start-Sleep -Milliseconds 200 }
    }

    $failures = 0
    function Check($name, $want, $url, $version) {
        $inst = "$w\inst-$name"
        $env:CODER_INSTALL_DIR = $inst
        $env:CODER_DOWNLOAD_URL = $url
        $env:CODER_VERSION = $version
        $out = & $Shell -NoProfile -ExecutionPolicy Bypass -File "$w\install.ps1" 2>&1 | Out-String
        $got = if ($LASTEXITCODE -eq 0) { 'ok' } else { 'refused' }
        $exe = Join-Path $inst 'coder.exe'
        if ($got -eq 'ok' -and -not ((Test-Path $exe) -and ((Get-Content $exe -Raw) -eq 'coder-test-binary'))) { $got = 'broken' }
        if ($got -eq 'refused' -and (Test-Path $exe)) { $got = 'refused-but-installed' }
        if ($got -eq $want) {
            Write-Host ("ok    {0,-20} {1}" -f $name, $want)
        } else {
            Write-Host ("FAIL  {0,-20} want {1}, got {2}" -f $name, $want, $got)
            Write-Host $out
            $script:failures++
        }
    }

    Check 'good' 'ok' "$base/good" $null
    Check 'tampered-archive' 'refused' "$base/tampered-archive" $null
    Check 'tampered-checksums' 'refused' "$base/tampered-checksums" $null
    Check 'forged-signature' 'refused' "$base/forged-signature" $null
    Check 'no-signature' 'refused' "$base/no-signature" $null
    Check 'http-mirror' 'refused' "http://localhost:$port/good" $null
    Check 'bad-version' 'refused' $null 'v1;calc'

    if ($failures -gt 0) { throw "$failures installer check(s) failed ($Shell)" }
    Write-Host "all installer checks passed ($Shell)"
    # The refused cases leave a non-zero exit code behind, which CI would
    # otherwise report as this script's result.
    $global:LASTEXITCODE = 0
} finally {
    if ($server) { Stop-Process -Id $server.Id -Force -ErrorAction SilentlyContinue }
    if ($cert) { Remove-Item "Cert:\LocalMachine\Root\$($cert.Thumbprint)" -ErrorAction SilentlyContinue }
    Pop-Location
    Remove-Item $w -Recurse -Force -ErrorAction SilentlyContinue
    'CODER_INSTALL_DIR', 'CODER_DOWNLOAD_URL', 'CODER_VERSION' | ForEach-Object { Remove-Item "env:$_" -ErrorAction SilentlyContinue }
}
