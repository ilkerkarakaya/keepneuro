<#
.SYNOPSIS
  KeepNeuro (kn) single-binary installer for Windows (PowerShell 5.1+).
.DESCRIPTION
  Downloads the official GitHub Release ZIP archive, verifies its SHA-256 checksum
  against SHA256SUMS.txt, verifies the exact binary version, and installs kn.exe.
.EXAMPLE
  irm https://raw.githubusercontent.com/ilkerkarakaya/keepneuro/main/scripts/install.ps1 | iex
.EXAMPLE
  .\install.ps1 -Version v2.8.0 -NoPath
#>
[CmdletBinding()]
param(
    [string]$Version = $(if ($env:KEEPNEURO_VERSION) { $env:KEEPNEURO_VERSION } else { "latest" }),
    [string]$InstallDir = $(if ($env:INSTALL_DIR) { $env:INSTALL_DIR } else { Join-Path $env:LOCALAPPDATA "keepneuro\bin" }),
    [string]$Repo = $(if ($env:KEEPNEURO_REPO) { $env:KEEPNEURO_REPO } else { "ilkerkarakaya/keepneuro" }),
    [string]$ExpectedSha256 = $(if ($env:KEEPNEURO_SHA256) { $env:KEEPNEURO_SHA256 } else { "" }),
    [string]$Token = $(if ($env:KEEPNEURO_TOKEN) { $env:KEEPNEURO_TOKEN } elseif ($env:GH_TOKEN) { $env:GH_TOKEN } elseif ($env:GITHUB_TOKEN) { $env:GITHUB_TOKEN } else { "" }),
    [string]$BaseUrl = $(if ($env:KEEPNEURO_BASE_URL) { $env:KEEPNEURO_BASE_URL } else { "" }),
    [switch]$AddToPath,
    [switch]$NoPath
)

# Isolate strict mode, error preference, and variables in a child scope so `irm ... | iex`
# never mutates the caller's interactive PowerShell session.
& {
    param($Version, $InstallDir, $Repo, $ExpectedSha256, $Token, $BaseUrlOverride, [bool]$WantAddToPath, [bool]$WantNoPath)

    Set-StrictMode -Version Latest
    $ErrorActionPreference = "Stop"
    $ProgressPreference = "SilentlyContinue" # the progress bar makes downloads in PowerShell 5.1 many times slower
    $origSecProto = [Net.ServicePointManager]::SecurityProtocol
    try {
        [Net.ServicePointManager]::SecurityProtocol = $origSecProto -bor [Net.SecurityProtocolType]::Tls12

        # Check PROCESSOR_ARCHITEW6432 first so 32-bit PowerShell on 64-bit / ARM64 Windows picks the native arch.
        $archRaw = if ($env:PROCESSOR_ARCHITEW6432) { $env:PROCESSOR_ARCHITEW6432 } else { $env:PROCESSOR_ARCHITECTURE }
        switch ($archRaw.ToUpperInvariant()) {
            "AMD64" { $arch = "amd64" }
            "ARM64" { $arch = "arm64" }
            default { throw "Unsupported Windows architecture: $archRaw" }
        }

        $releaseObj = $null
        if ($BaseUrlOverride) {
            if ($Version -eq "latest") {
                throw "-Version vX.Y.Z is required when -BaseUrl / KEEPNEURO_BASE_URL is set."
            }
        } elseif ($Token) {
            $apiHeaders = @{
                "Authorization"        = "Bearer $Token"
                "Accept"               = "application/vnd.github+json"
                "User-Agent"           = "keepneuro-installer"
                "X-GitHub-Api-Version" = "2022-11-28"
            }
            $relUri = if ($Version -eq "latest") {
                "https://api.github.com/repos/$Repo/releases/latest"
            } else {
                "https://api.github.com/repos/$Repo/releases/tags/$Version"
            }
            $releaseObj = Invoke-RestMethod -Uri $relUri -Headers $apiHeaders -UseBasicParsing
            if ($Version -eq "latest") {
                $tag = [string]$releaseObj.tag_name
                if (-not $tag -or -not $tag.StartsWith("v")) {
                    throw "Could not resolve latest release tag from $Repo via GitHub API (pass -Version vX.Y.Z)."
                }
                $Version = $tag
            }
        } elseif ($Version -eq "latest") {
            # Resolve latest tag via HTML redirect (avoids unauthenticated api.github.com 60 req/hr NAT rate limits).
            $req = [System.Net.HttpWebRequest]::Create("https://github.com/$Repo/releases/latest")
            $req.UserAgent = "keepneuro-installer"
            $req.AllowAutoRedirect = $true
            $resp = $req.GetResponse()
            try {
                $finalUri = $resp.ResponseUri.AbsoluteUri
            }
            finally {
                $resp.Close()
            }
            $tag = ($finalUri -split "/")[-1]
            if (-not $tag -or -not $tag.StartsWith("v")) {
                throw "Could not resolve latest release tag from $Repo (pass -Version vX.Y.Z or set GH_TOKEN/GITHUB_TOKEN for private repos)."
            }
            $Version = $tag
        }

        $verNum = $Version.TrimStart("v")
        $archive = "kn_${verNum}_windows_${arch}.zip"
        $baseUrl = if ($BaseUrlOverride) { $BaseUrlOverride.TrimEnd("/") } else { "https://github.com/$Repo/releases/download/$Version" }

        $tmpDir = Join-Path ([System.IO.Path]::GetTempPath()) ("keepneuro-install-" + [Guid]::NewGuid().ToString("N"))
        New-Item -ItemType Directory -Path $tmpDir -Force | Out-Null
        $stagedBin = $null
        $stagedLicense = $null
        $stagedNotice = $null

        try {
            $zipPath = Join-Path $tmpDir $archive
            $sumsPath = Join-Path $tmpDir "SHA256SUMS.txt"

            Write-Host "Downloading $archive ($Version)..."
            if ($BaseUrlOverride) {
                Invoke-WebRequest -Uri "$baseUrl/$archive" -OutFile $zipPath -UseBasicParsing
                Invoke-WebRequest -Uri "$baseUrl/SHA256SUMS.txt" -OutFile $sumsPath -UseBasicParsing
            } elseif ($Token) {
                # Download private release assets via GitHub API without forwarding Authorization
                # across the 302 redirect to pre-signed asset storage (required on PowerShell 5.1).
                $downloadPrivateAsset = {
                    param($AssetName, $DestPath)
                    $asset = $releaseObj.assets | Where-Object { $_.name -eq $AssetName } | Select-Object -First 1
                    if ($null -eq $asset -or -not $asset.url) {
                        throw "Asset $AssetName not found in release $Version of $Repo."
                    }
                    $areq = [System.Net.HttpWebRequest]::Create([string]$asset.url)
                    $areq.UserAgent = "keepneuro-installer"
                    $areq.Accept = "application/octet-stream"
                    $areq.Headers["Authorization"] = "Bearer $Token"
                    $areq.Headers["X-GitHub-Api-Version"] = "2022-11-28"
                    $areq.AllowAutoRedirect = $false
                    $aresp = $areq.GetResponse()
                    $redirectUrl = $null
                    try {
                        $code = [int]$aresp.StatusCode
                        if ($code -ge 300 -and $code -lt 400) {
                            $redirectUrl = $aresp.Headers["Location"]
                        } else {
                            $srcStream = $aresp.GetResponseStream()
                            $dstStream = [System.IO.File]::Create($DestPath)
                            try {
                                $srcStream.CopyTo($dstStream)
                            }
                            finally {
                                $dstStream.Dispose()
                                $srcStream.Dispose()
                            }
                        }
                    }
                    finally {
                        $aresp.Close()
                    }
                    if ($redirectUrl) {
                        Invoke-WebRequest -Uri $redirectUrl -OutFile $DestPath -UseBasicParsing
                    }
                }
                & $downloadPrivateAsset $archive $zipPath
                & $downloadPrivateAsset "SHA256SUMS.txt" $sumsPath
            } else {
                Invoke-WebRequest -Uri "$baseUrl/$archive" -OutFile $zipPath -UseBasicParsing
                Invoke-WebRequest -Uri "$baseUrl/SHA256SUMS.txt" -OutFile $sumsPath -UseBasicParsing
            }

            # Require exactly one valid 64-hex SHA-256 entry matching $archive (reject missing, malformed, or duplicate entries).
            $expectedMatches = @()
            foreach ($line in Get-Content -Path $sumsPath) {
                $trimmed = $line.Trim()
                if (-not $trimmed) { continue }
                $parts = $trimmed -split "\s+"
                if ($parts.Length -eq 2) {
                    $name = $parts[1].TrimStart("*")
                    if ($name -ceq $archive) {
                        $cand = $parts[0].ToLowerInvariant()
                        if ($cand -notmatch "^[0-9a-f]{64}$") {
                            throw "Malformed checksum entry for $archive in SHA256SUMS.txt: $cand"
                        }
                        $expectedMatches += $cand
                    }
                }
            }
            if ($expectedMatches.Count -ne 1) {
                throw "Expected exactly one valid 64-hex checksum entry for $archive in SHA256SUMS.txt (found $($expectedMatches.Count))."
            }
            $expected = $expectedMatches[0]

            $sha = [System.Security.Cryptography.SHA256]::Create()
            $fs = [System.IO.File]::OpenRead($zipPath)
            try {
                $actual = ([BitConverter]::ToString($sha.ComputeHash($fs)) -replace "-", "").ToLowerInvariant()
            }
            finally {
                $fs.Dispose()
                $sha.Dispose()
            }
            if ($actual -ne $expected) {
                throw "SHA-256 mismatch for $archive`n  expected: $expected`n  actual:   $actual"
            }
            if ($ExpectedSha256) {
                $pinned = $ExpectedSha256.Trim().ToLowerInvariant()
                if ($actual -ne $pinned) {
                    throw "Independent ExpectedSha256 mismatch for $archive`n  pinned: $pinned`n  actual: $actual"
                }
            }
            Write-Host "Verified SHA-256: $actual"

            $extractDir = Join-Path $tmpDir "extract"
            Add-Type -AssemblyName System.IO.Compression.FileSystem
            [System.IO.Compression.ZipFile]::ExtractToDirectory($zipPath, $extractDir)
            $srcBin = Join-Path $extractDir "kn.exe"
            if (-not (Test-Path -LiteralPath $srcBin -PathType Leaf)) {
                throw "kn.exe not found inside $archive"
            }

            New-Item -ItemType Directory -Path $InstallDir -Force | Out-Null
            $dstBin = Join-Path $InstallDir "kn.exe"
            if (Test-Path -LiteralPath $dstBin -PathType Container) {
                throw "Cannot install kn.exe: destination '$dstBin' is a directory."
            }
            $nonce = [Guid]::NewGuid().ToString("N").Substring(0, 12)
            # Keep .exe extension on staged binary so PowerShell executes `& $stagedBin version` natively.
            $stagedBin = Join-Path $InstallDir "kn.new.$nonce.exe"
            $oldBin = Join-Path $InstallDir "kn.old.$nonce.bak"

            # Stage and verify exact version of replacement binary BEFORE touching any existing installation.
            Copy-Item -LiteralPath $srcBin -Destination $stagedBin -Force
            $verOut = (& $stagedBin version | Out-String).Trim()
            $expectedVerOut = "kn $verNum"
            if ($LASTEXITCODE -ne 0 -or $verOut -cne $expectedVerOut) {
                Remove-Item -LiteralPath $stagedBin -Force -ErrorAction SilentlyContinue
                throw "Staged kn.exe version mismatch (exit=$LASTEXITCODE, got='$verOut', expected='$expectedVerOut')."
            }

            # Pre-stage license and third-party notices BEFORE replacing any existing binary so
            # notice installation failures never leave stale notices or silently report success.
            $srcNotice = Join-Path $extractDir "THIRD_PARTY_NOTICES.txt"
            $srcLicense = Join-Path $extractDir "LICENSE"
            $hasNotice = Test-Path -LiteralPath $srcNotice -PathType Leaf
            $hasLicense = Test-Path -LiteralPath $srcLicense -PathType Leaf
            $noticeDir = Join-Path $InstallDir "licenses"
            $stagedLicense = $null
            $stagedNotice = $null
            $prevLicenseBak = $null
            $prevNoticeBak = $null
            $hadPrevLicense = $false
            $hadPrevNotice = $false
            $licInstalled = $false
            $noticeInstalled = $false
            $createdNoticeDir = $false
            $dstLicense = Join-Path $noticeDir "LICENSE"
            $dstNotice = Join-Path $noticeDir "THIRD_PARTY_NOTICES.txt"
            if ($hasNotice -or $hasLicense) {
                if (-not (Test-Path -LiteralPath $noticeDir)) {
                    $createdNoticeDir = $true
                }
                New-Item -ItemType Directory -Path $noticeDir -Force | Out-Null
                if ($hasLicense) {
                    if (Test-Path -LiteralPath $dstLicense -PathType Leaf) {
                        $hadPrevLicense = $true
                        $prevLicenseBak = Join-Path $tmpDir "LICENSE.prev"
                        Copy-Item -LiteralPath $dstLicense -Destination $prevLicenseBak -Force
                    }
                    $stagedLicense = Join-Path $noticeDir "LICENSE.new.$nonce.tmp"
                    Copy-Item -LiteralPath $srcLicense -Destination $stagedLicense -Force
                }
                if ($hasNotice) {
                    if (Test-Path -LiteralPath $dstNotice -PathType Leaf) {
                        $hadPrevNotice = $true
                        $prevNoticeBak = Join-Path $tmpDir "THIRD_PARTY_NOTICES.prev"
                        Copy-Item -LiteralPath $dstNotice -Destination $prevNoticeBak -Force
                    }
                    $stagedNotice = Join-Path $noticeDir "THIRD_PARTY_NOTICES.new.$nonce.tmp"
                    Copy-Item -LiteralPath $srcNotice -Destination $stagedNotice -Force
                }
            }

            $hadPrev = Test-Path -LiteralPath $dstBin -PathType Leaf
            $binSwapped = $false
            try {
                if ($hadPrev) {
                    # Single Win32 ReplaceFileW atomic swap with brief retries for transient Windows AV scan locks.
                    $replaced = $false
                    for ($attempt = 1; $attempt -le 5; $attempt++) {
                        try {
                            [System.IO.File]::Replace($stagedBin, $dstBin, $oldBin, $true)
                            $replaced = $true
                            break
                        } catch [System.IO.IOException] {
                            if ($attempt -eq 5) { throw }
                            Start-Sleep -Milliseconds (150 * $attempt)
                        }
                    }
                    if (-not $replaced) { throw "Failed to atomically replace $dstBin." }
                } else {
                    Move-Item -LiteralPath $stagedBin -Destination $dstBin -Force
                }
                $binSwapped = $true
                if ($stagedLicense) {
                    if (Test-Path -LiteralPath $dstLicense -PathType Container) {
                        throw "Cannot install LICENSE: destination '$dstLicense' is a directory."
                    }
                    Move-Item -LiteralPath $stagedLicense -Destination $dstLicense -Force
                    $stagedLicense = $null
                    $licInstalled = $true
                }
                if ($stagedNotice) {
                    if (Test-Path -LiteralPath $dstNotice -PathType Container) {
                        throw "Cannot install THIRD_PARTY_NOTICES.txt: destination '$dstNotice' is a directory."
                    }
                    Move-Item -LiteralPath $stagedNotice -Destination $dstNotice -Force
                    $stagedNotice = $null
                    $noticeInstalled = $true
                }
            }
            catch {
                Remove-Item -LiteralPath $stagedBin -Force -ErrorAction SilentlyContinue
                if ($stagedLicense) { Remove-Item -LiteralPath $stagedLicense -Force -ErrorAction SilentlyContinue }
                if ($stagedNotice) { Remove-Item -LiteralPath $stagedNotice -Force -ErrorAction SilentlyContinue }
                if ($hadPrev -and (Test-Path -LiteralPath $oldBin)) {
                    if (Test-Path -LiteralPath $dstBin) {
                        try { [System.IO.File]::Replace($oldBin, $dstBin, $null, $true) } catch {
                            Move-Item -LiteralPath $oldBin -Destination $dstBin -Force -ErrorAction SilentlyContinue
                        }
                    } else {
                        Move-Item -LiteralPath $oldBin -Destination $dstBin -Force -ErrorAction SilentlyContinue
                    }
                } elseif (-not $hadPrev -and $binSwapped -and (Test-Path -LiteralPath $dstBin -PathType Leaf)) {
                    Remove-Item -LiteralPath $dstBin -Force -ErrorAction SilentlyContinue
                }
                if ($hadPrevLicense -and $prevLicenseBak -and (Test-Path -LiteralPath $prevLicenseBak) -and -not (Test-Path -LiteralPath $dstLicense -PathType Container)) {
                    Copy-Item -LiteralPath $prevLicenseBak -Destination $dstLicense -Force -ErrorAction SilentlyContinue
                } elseif (-not $hadPrevLicense -and $licInstalled -and (Test-Path -LiteralPath $dstLicense -PathType Leaf)) {
                    Remove-Item -LiteralPath $dstLicense -Force -ErrorAction SilentlyContinue
                }
                if ($hadPrevNotice -and $prevNoticeBak -and (Test-Path -LiteralPath $prevNoticeBak) -and -not (Test-Path -LiteralPath $dstNotice -PathType Container)) {
                    Copy-Item -LiteralPath $prevNoticeBak -Destination $dstNotice -Force -ErrorAction SilentlyContinue
                } elseif (-not $hadPrevNotice -and $noticeInstalled -and (Test-Path -LiteralPath $dstNotice -PathType Leaf)) {
                    Remove-Item -LiteralPath $dstNotice -Force -ErrorAction SilentlyContinue
                }
                if ($createdNoticeDir -and (Test-Path -LiteralPath $noticeDir -PathType Container)) {
                    if (@(Get-ChildItem -LiteralPath $noticeDir -Force -ErrorAction SilentlyContinue).Count -eq 0) {
                        Remove-Item -LiteralPath $noticeDir -Force -ErrorAction SilentlyContinue
                    }
                }
                throw
            }
            if (Test-Path -LiteralPath $oldBin) {
                Remove-Item -LiteralPath $oldBin -Force -ErrorAction SilentlyContinue
                if (Test-Path -LiteralPath $oldBin) {
                    # Still running. The receipt lets the new kn delete exactly this file later.
                    try {
                        $sha = [System.Security.Cryptography.SHA256]::Create()
                        $fs = [System.IO.File]::Open($oldBin, [System.IO.FileMode]::Open, [System.IO.FileAccess]::Read, [System.IO.FileShare]::ReadWrite -bor [System.IO.FileShare]::Delete)
                        try { $oldSum = ([BitConverter]::ToString($sha.ComputeHash($fs)) -replace "-", "").ToLowerInvariant() } finally { $fs.Dispose(); $sha.Dispose() }
                        [System.IO.File]::WriteAllText("$oldBin.replaced", $oldSum)
                    } catch {
                        Write-Warning "The previous program is still running and stays at $oldBin. You can delete it later."
                    }
                }
            }

            Write-Host "Installed $verOut -> $dstBin"

            $envAddPath = ($env:KEEPNEURO_ADD_TO_PATH -eq "1" -or $env:KEEPNEURO_ADD_TO_PATH -eq "true")
            $envNoPath = ($env:KEEPNEURO_NO_PATH -eq "1" -or $env:KEEPNEURO_NO_PATH -eq "true")
            # Precedence: explicit -AddToPath / KEEPNEURO_ADD_TO_PATH=1 > -NoPath / KEEPNEURO_NO_PATH=1 > default add.
            $shouldAddPath = if ($WantAddToPath -or $envAddPath) { $true } elseif ($WantNoPath -or $envNoPath) { $false } else { $true }

            # Read User PATH without expanding REG_EXPAND_SZ tokens (preserving %USERPROFILE% etc.).
            # Never request writable registry access when PATH updates are disabled (-NoPath / KEEPNEURO_NO_PATH=1).
            $envRegKey = $null
            try {
                $envRegKey = [Microsoft.Win32.Registry]::CurrentUser.OpenSubKey("Environment", $shouldAddPath)
                if ($null -eq $envRegKey) {
                    Write-Warning "Could not access HKCU\Environment to inspect/update User PATH. Add $InstallDir to PATH manually."
                } else {
                    $userPathRaw = $envRegKey.GetValue("Path", "", [Microsoft.Win32.RegistryValueOptions]::DoNotExpandEnvironmentNames)
                    $userPathExpanded = [Environment]::ExpandEnvironmentVariables([string]$userPathRaw)
                    $pathEntries = @()
                    if ($userPathExpanded) {
                        $pathEntries = $userPathExpanded -split ";" | Where-Object { $_ -ne "" }
                    }
                    $alreadyOnPath = $false
                    foreach ($entry in $pathEntries) {
                        if ($entry.TrimEnd("\").Equals($InstallDir.TrimEnd("\"), [StringComparison]::OrdinalIgnoreCase)) {
                            $alreadyOnPath = $true
                            break
                        }
                    }
                    if (-not $alreadyOnPath) {
                        if ($shouldAddPath) {
                            $newPath = if ($userPathRaw) { "$userPathRaw;$InstallDir" } else { $InstallDir }
                            $valKind = [Microsoft.Win32.RegistryValueKind]::ExpandString
                            try {
                                $valKind = $envRegKey.GetValueKind("Path")
                            } catch {
                                if (-not ($newPath -match "%[^%]+%")) {
                                    $valKind = [Microsoft.Win32.RegistryValueKind]::String
                                }
                            }
                            $envRegKey.SetValue("Path", $newPath, $valKind)
                            Write-Host "Added $InstallDir to your User PATH (restart your terminal or IDE process so it inherits the updated environment)."
                        } else {
                            Write-Host ""
                            Write-Host "User PATH update skipped (-NoPath / KEEPNEURO_NO_PATH=1). Add $InstallDir to your PATH:"
                            Write-Host "  `$env:Path = `"$InstallDir;`$env:Path`""
                        }
                    }
                }
            }
            catch {
                Write-Warning "Skipped User PATH registry update ($($_.Exception.Message)). kn.exe is installed at $dstBin; add $InstallDir to PATH manually."
            }
            finally {
                if ($null -ne $envRegKey) { $envRegKey.Dispose() }
            }
            if ($hadPrev -or (Get-Command kn -ErrorAction SilentlyContinue)) {
                # Assistant hooks, skills and projects set up by an earlier version.
                & $dstBin update | Out-Host
                if ($LASTEXITCODE -ne 0) {
                    Write-Warning "Run '$dstBin update' to finish the upgrade."
                }
            }
            Write-Host ""
            Write-Host "Next step in any project directory:"
            Write-Host "  kn init"
        }
        finally {
            if ($stagedBin -and (Test-Path -LiteralPath $stagedBin -PathType Leaf)) {
                Remove-Item -LiteralPath $stagedBin -Force -ErrorAction SilentlyContinue
            }
            if ($stagedLicense -and (Test-Path -LiteralPath $stagedLicense -PathType Leaf)) {
                Remove-Item -LiteralPath $stagedLicense -Force -ErrorAction SilentlyContinue
            }
            if ($stagedNotice -and (Test-Path -LiteralPath $stagedNotice -PathType Leaf)) {
                Remove-Item -LiteralPath $stagedNotice -Force -ErrorAction SilentlyContinue
            }
            if (Test-Path -LiteralPath $tmpDir) {
                Remove-Item -LiteralPath $tmpDir -Recurse -Force -ErrorAction SilentlyContinue
            }
        }
    }
    finally {
        [Net.ServicePointManager]::SecurityProtocol = $origSecProto
    }
} -Version $Version -InstallDir $InstallDir -Repo $Repo -ExpectedSha256 $ExpectedSha256 -Token $Token -BaseUrlOverride $BaseUrl -WantAddToPath ([bool]$AddToPath) -WantNoPath ([bool]$NoPath)
