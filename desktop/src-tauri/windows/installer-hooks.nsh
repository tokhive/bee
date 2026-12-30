; Steps added to Tauri's NSIS installer.
;
; Tauri closes the running app before it replaces or removes files, but not
; the bee.exe the app runs. That one stops by itself once the app is gone, after
; finishing its requests, and until then Windows does not let its file be
; written or deleted. So: close the app first, then wait for bee.exe, for as
; long as the app itself would (STOP_GRACE in src/service.rs) and a little more.
; If it is still in use after that, for example because it was started by hand,
; the installer goes on and reports the file it cannot write.
!macro WAIT_FOR_BEE
  !insertmacro CheckIfAppIsRunning "$INSTDIR\${MAINBINARYNAME}.exe" "${PRODUCTNAME}"
  StrCpy $R8 0
  ${While} ${FileExists} "$INSTDIR\bee.exe"
    ClearErrors
    FileOpen $R9 "$INSTDIR\bee.exe" a
    ${IfNot} ${Errors}
      FileClose $R9
      ${Break}
    ${EndIf}
    ${If} $R8 = 0
      DetailPrint "Waiting for Bee to finish its requests..."
    ${EndIf}
    ${If} $R8 >= 120
      ${Break}
    ${EndIf}
    IntOp $R8 $R8 + 1
    Sleep 250
  ${EndWhile}
  ClearErrors
!macroend

!macro NSIS_HOOK_PREINSTALL
  !insertmacro WAIT_FOR_BEE
!macroend

!macro NSIS_HOOK_PREUNINSTALL
  !insertmacro WAIT_FOR_BEE
!macroend
