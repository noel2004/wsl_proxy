# App Control for Business

This guide covers building a Smart App Control (SAC)-equivalent App Control for Business policy via CLI on a Windows Pro/Enterprise/Server host, validating it in Audit Mode on target hosts, and switching to Enforcement Mode.

## Prerequisites

* **Build Host:** Elevated (Administrator) PowerShell session on Windows Pro, Enterprise, Education, or Server with the `ConfigCI` module available.
* **Working Directory:** `C:\WDAC` exists on the build host.
* **Certificate:** Public RSA code-signing certificate (2048, 3072, or 4096-bit) exported to `C:\WDAC\MyAppSign.cer`.
* **Signed Binaries:** Your application's `.exe`, `.dll`, and script files are signed with the corresponding private key.

---

## Step 1: Build and Compile the Audit-Mode Policy (Windows Pro CLI)

### 1.1 Create a SAC-Equivalent Base Policy in Audit Mode

Start from Windows' built-in `SmartAppControl.xml` template and remove the `Enabled:Conditional Windows Lockdown Policy` rule (required for custom App Control policies). If `SmartAppControl.xml` is absent on the current build, the script falls back to `AllowMicrosoft.xml` with Intelligent Security Graph (Option 14) enabled.

```powershell
Set-Location C:\WDAC

$sacTemplate = "$env:windir\schemas\CodeIntegrity\ExamplePolicies\SmartAppControl.xml"
if (Test-Path $sacTemplate) {
  Copy-Item $sacTemplate C:\WDAC\BasePolicy.xml -Force
  [xml]$xml = Get-Content C:\WDAC\BasePolicy.xml
  $cond = $xml.SiPolicy.Rules.Rule | Where-Object { $_.Option -eq 'Enabled:Conditional Windows Lockdown Policy' }
  if ($cond) {
    $null = $xml.SiPolicy.Rules.RemoveChild($cond)
    $xml.Save("C:\WDAC\BasePolicy.xml")
  }
} else {
  Copy-Item "$env:windir\schemas\CodeIntegrity\ExamplePolicies\AllowMicrosoft.xml" C:\WDAC\BasePolicy.xml -Force
  Set-RuleOption -FilePath C:\WDAC\BasePolicy.xml -Option 14  # Intelligent Security Graph
  Set-RuleOption -FilePath C:\WDAC\BasePolicy.xml -Option 16  # Update Policy No Reboot
  Set-RuleOption -FilePath C:\WDAC\BasePolicy.xml -Option 17  # Allow Supplemental Policies
}

Set-CIPolicyIdInfo -FilePath C:\WDAC\BasePolicy.xml -PolicyName "CustomSAC" -ResetPolicyID
Set-CIPolicyVersion -FilePath C:\WDAC\BasePolicy.xml -Version "1.0.0.0"
Set-RuleOption -FilePath C:\WDAC\BasePolicy.xml -Option 3   # Audit Mode
Set-RuleOption -FilePath C:\WDAC\BasePolicy.xml -Option 6   # Allow unsigned policy updates
Set-RuleOption -FilePath C:\WDAC\BasePolicy.xml -Option 9   # Advanced Boot Options Menu
Set-RuleOption -FilePath C:\WDAC\BasePolicy.xml -Option 10  # Boot Audit on Failure
```

**Verification:** Confirm `Enabled:Audit Mode` and `Enabled:Intelligent Security Graph Authorization` appear, and `Conditional Windows Lockdown Policy` does **not**:

```powershell
Select-String -Path C:\WDAC\BasePolicy.xml -Pattern "Audit Mode|Intelligent Security Graph|Conditional Windows Lockdown"
```

### 1.2 Add the Certificate Allow Rule and Compile to `.cip`

```powershell
Add-SignerRule -FilePath C:\WDAC\BasePolicy.xml -CertificatePath C:\WDAC\MyAppSign.cer -User
$policyId = ([xml](Get-Content C:\WDAC\BasePolicy.xml)).SiPolicy.PolicyID
ConvertFrom-CIPolicy -XmlFilePath C:\WDAC\BasePolicy.xml -BinaryFilePath "C:\WDAC\$policyId.cip"
```

**Verification:** Confirm a non-empty `{GUID}.cip` binary file exists in `C:\WDAC`:

```powershell
Get-ChildItem C:\WDAC\*.cip
```

---

## Step 2: Deploy in Audit Mode and Validate (Target Hosts)

### 2.1 Apply the Audit-Mode Policy and Turn Off SAC

Copy `C:\WDAC\{GUID}.cip` to a target host and run the following in an elevated Command Prompt or PowerShell:

```cmd
citool.exe --update-policy C:\Path\To\{GUID}.cip
```

Explicitly turn **Off** Smart App Control in `Windows Security → App & browser control → Smart App Control settings` (do not leave it in Evaluation mode).

### 2.2 Exercise the Workload and Inspect Audit Logs

Launch your signed app, exercise every feature, run installers/updaters, and reboot the host once so startup services and drivers are evaluated. Then inspect binary audit events (**Event ID 3076**):

```powershell
Get-WinEvent -FilterHashtable @{ LogName='Microsoft-Windows-CodeIntegrity/Operational'; Id=3076 } -MaxEvents 100 |
  ForEach-Object {
    $data = ([xml]$_.ToXml()).Event.EventData.Data
    [PSCustomObject]@{
      Time    = $_.TimeCreated
      Policy  = ($data | Where-Object Name -eq 'PolicyName').'#text'
      File    = ($data | Where-Object Name -eq 'File Name').'#text'
      Process = ($data | Where-Object Name -eq 'Process Name').'#text'
    }
  } | Format-Table -AutoSize
```

Also check for script/MSI audit events (**Event ID 8028**) if your app uses `.ps1`, `.bat`, or `.msi` files:

```powershell
Get-WinEvent -FilterHashtable @{ LogName='Microsoft-Windows-AppLocker/MSI and Script'; Id=8028 } -MaxEvents 50 |
  Select-Object TimeCreated, Message
```

### 2.3 Close Any Gaps

If legitimate third-party DLLs or helper tools appear in Event ID 3076 or 8028:
* Sign them with your internal RSA certificate, **or**
* Build a supplemental policy on the Windows Pro host, compile it, and deploy it alongside the base policy:

```powershell
New-CIPolicy -FilePath C:\WDAC\AppSupp.xml -ScanPath C:\Path\To\Folder -Level FilePublisher -Fallback Hash -UserPEs -MultiplePolicyFormat
Set-CIPolicyIdInfo -FilePath C:\WDAC\AppSupp.xml -SupplementsBasePolicyID $policyId
$suppId = ([xml](Get-Content C:\WDAC\AppSupp.xml)).SiPolicy.PolicyID
ConvertFrom-CIPolicy -XmlFilePath C:\WDAC\AppSupp.xml -BinaryFilePath "C:\WDAC\$suppId.cip"
```

**Verification:**
1. `citool.exe -lp -json` lists `CustomSAC` with `IsEnforced: false`.
2. Re-running your full app workflow and rebooting produces **zero new unexpected Event ID 3076 or 8028 entries** for your app, its dependencies, or required host tools.

---

## Step 3: Switch to Enforcement Mode and Re-Deploy

### 3.1 Remove Audit Mode and Recompile (Windows Pro CLI)

Keep the same `PolicyID` and increment the version so `citool.exe` updates the existing policy in place:

```powershell
Set-Location C:\WDAC
Copy-Item C:\WDAC\BasePolicy.xml C:\WDAC\BasePolicy_Enforced.xml -Force
Set-RuleOption -FilePath C:\WDAC\BasePolicy_Enforced.xml -Option 3 -Delete
Set-CIPolicyVersion -FilePath C:\WDAC\BasePolicy_Enforced.xml -Version "1.0.0.1"
$policyId = ([xml](Get-Content C:\WDAC\BasePolicy_Enforced.xml)).SiPolicy.PolicyID
ConvertFrom-CIPolicy -XmlFilePath C:\WDAC\BasePolicy_Enforced.xml -BinaryFilePath "C:\WDAC\$policyId.cip"
```

### 3.2 Deploy the Enforced Policy (Target Hosts)

Copy the updated `{GUID}.cip` to each target host and apply it from an elevated prompt:

```cmd
citool.exe --update-policy C:\Path\To\{GUID}.cip
```

*(Rollback: Because Option 6 is enabled, you can remove the policy at any time via `citool.exe --remove-policy "{GUID}"`.)*

---

## Final Verification (Target Hosts)

1. **Confirm Enforcement Status:** Run `citool.exe -lp -json` in an elevated prompt and verify `CustomSAC` shows `IsEnforced: true`.
2. **Confirm SAC Is Permanently Off:** Run the following in elevated PowerShell and verify it returns `0` (`0` = Off, `1` = On, `2` = Evaluation):
   ```powershell
   Get-ItemPropertyValue -Path "HKLM:\SYSTEM\CurrentControlSet\Control\CI\Policy" -Name "VerifiedAndReputablePolicyState"
   ```
   *(Do not re-enable SAC in Windows Security; leave Microsoft Defender enabled so Intelligent Security Graph reputation checks remain active.)*
3. **Functional Test:**
   * Launch your signed app and verify it runs normally with zero **Event ID 3077** blocks in `Microsoft-Windows-CodeIntegrity/Operational`.
   * Launch an unsigned test `.exe` and verify it is blocked and logs **Event ID 3077** (or **Event ID 8029** for unsigned scripts/MSIs).