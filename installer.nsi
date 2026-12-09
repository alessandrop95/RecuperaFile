; Installer di RecuperaFile (si compila con: makensis installer.nsi)
Unicode true
!include "MUI2.nsh"

!define VERSIONE "2.0.0"
Name "RecuperaFile ${VERSIONE}"
OutFile "dist\RecuperaFile-Setup-${VERSIONE}.exe"
InstallDir "$PROGRAMFILES64\RecuperaFile"
InstallDirRegKey HKLM "Software\RecuperaFile" "Percorso"
RequestExecutionLevel admin
SetCompressor /SOLID lzma
BrandingText "RecuperaFile ${VERSIONE}"

VIProductVersion "2.0.0.0"
VIAddVersionKey /LANG=1040 "ProductName" "RecuperaFile"
VIAddVersionKey /LANG=1040 "FileDescription" "Installazione di RecuperaFile"
VIAddVersionKey /LANG=1040 "FileVersion" "${VERSIONE}"
VIAddVersionKey /LANG=1040 "ProductVersion" "${VERSIONE}"
VIAddVersionKey /LANG=1040 "LegalCopyright" "Uso personale"

!define MUI_ICON "winres\app.ico"
!define MUI_UNICON "winres\app.ico"
!define MUI_ABORTWARNING
!define MUI_WELCOMEPAGE_TITLE "Installazione di RecuperaFile ${VERSIONE}"
!define MUI_WELCOMEPAGE_TEXT "RecuperaFile recupera foto, video e documenti cancellati o persi da chiavette, schede di memoria e dischi.$\r$\n$\r$\nATTENZIONE: se devi recuperare file dal disco su cui stai per installare (di solito C:), annulla l'installazione e usa la versione portatile RecuperaFile.exe da una chiavetta o da un altro disco. Installare scrive nuovi dati che potrebbero sovrascrivere i file da recuperare."
!insertmacro MUI_PAGE_WELCOME
!insertmacro MUI_PAGE_DIRECTORY
!insertmacro MUI_PAGE_COMPONENTS
!insertmacro MUI_PAGE_INSTFILES
!define MUI_FINISHPAGE_RUN "$INSTDIR\RecuperaFile.exe"
!define MUI_FINISHPAGE_RUN_TEXT "Avvia RecuperaFile"
!define MUI_FINISHPAGE_SHOWREADME "$INSTDIR\LEGGIMI.txt"
!define MUI_FINISHPAGE_SHOWREADME_TEXT "Leggi la guida"
!define MUI_FINISHPAGE_SHOWREADME_NOTCHECKED
!insertmacro MUI_PAGE_FINISH
!insertmacro MUI_UNPAGE_CONFIRM
!insertmacro MUI_UNPAGE_INSTFILES
!insertmacro MUI_LANGUAGE "Italian"

Section "RecuperaFile (obbligatorio)" SecMain
  SectionIn RO
  SetShellVarContext all
  SetOutPath "$INSTDIR"
  File "dist\RecuperaFile.exe"
  File "LEGGIMI.txt"
  WriteUninstaller "$INSTDIR\Disinstalla.exe"
  CreateDirectory "$SMPROGRAMS\RecuperaFile"
  CreateShortcut "$SMPROGRAMS\RecuperaFile\RecuperaFile.lnk" "$INSTDIR\RecuperaFile.exe"
  CreateShortcut "$SMPROGRAMS\RecuperaFile\Guida.lnk" "$INSTDIR\LEGGIMI.txt"
  CreateShortcut "$SMPROGRAMS\RecuperaFile\Disinstalla RecuperaFile.lnk" "$INSTDIR\Disinstalla.exe"
  WriteRegStr HKLM "Software\RecuperaFile" "Percorso" "$INSTDIR"
  !define UNINST "Software\Microsoft\Windows\CurrentVersion\Uninstall\RecuperaFile"
  WriteRegStr HKLM "${UNINST}" "DisplayName" "RecuperaFile"
  WriteRegStr HKLM "${UNINST}" "DisplayVersion" "${VERSIONE}"
  WriteRegStr HKLM "${UNINST}" "Publisher" "RecuperaFile"
  WriteRegStr HKLM "${UNINST}" "DisplayIcon" "$INSTDIR\RecuperaFile.exe"
  WriteRegStr HKLM "${UNINST}" "UninstallString" '"$INSTDIR\Disinstalla.exe"'
  WriteRegStr HKLM "${UNINST}" "InstallLocation" "$INSTDIR"
  WriteRegDWORD HKLM "${UNINST}" "NoModify" 1
  WriteRegDWORD HKLM "${UNINST}" "NoRepair" 1
  WriteRegDWORD HKLM "${UNINST}" "EstimatedSize" 8000
SectionEnd

Section "Collegamento sul desktop" SecDesk
  SetShellVarContext all
  CreateShortcut "$DESKTOP\RecuperaFile.lnk" "$INSTDIR\RecuperaFile.exe"
SectionEnd

!insertmacro MUI_FUNCTION_DESCRIPTION_BEGIN
  !insertmacro MUI_DESCRIPTION_TEXT ${SecMain} "Il programma e la guida."
  !insertmacro MUI_DESCRIPTION_TEXT ${SecDesk} "Un'icona sul desktop per avviare RecuperaFile."
!insertmacro MUI_FUNCTION_DESCRIPTION_END

Section "Uninstall"
  SetShellVarContext all
  Delete "$INSTDIR\RecuperaFile.exe"
  Delete "$INSTDIR\LEGGIMI.txt"
  Delete "$INSTDIR\Disinstalla.exe"
  RMDir "$INSTDIR"
  Delete "$SMPROGRAMS\RecuperaFile\*.lnk"
  RMDir "$SMPROGRAMS\RecuperaFile"
  Delete "$DESKTOP\RecuperaFile.lnk"
  DeleteRegKey HKLM "Software\Microsoft\Windows\CurrentVersion\Uninstall\RecuperaFile"
  DeleteRegKey HKLM "Software\RecuperaFile"
SectionEnd
