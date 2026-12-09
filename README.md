<p align="center"><img src="ui/icons/icon-256.png" width="128" alt="Logo RecuperaFile"></p>

<h1 align="center">RecuperaFile</h1>

<p align="center">Programma per Windows che recupera foto, video e documenti cancellati o persi<br>da chiavette USB, schede di memoria, hard disk e SSD.</p>

<p align="center"><a href="../../releases/latest"><b>Scarica l'ultima versione</b></a></p>

---

## Download

Dalla pagina [Releases](../../releases/latest) scegli:

- **RecuperaFile-Setup-x.y.z.exe**: installer con collegamenti nel menu Start e sul desktop.
- **RecuperaFile.exe**: versione portatile, non richiede installazione.

> **Importante:** se devi recuperare file dal disco C:, non installare nulla su C:.
> Usa la versione portatile da una chiavetta o da un altro disco.

Al primo avvio Windows potrebbe mostrare "Windows ha protetto il PC", perché il programma
non è firmato digitalmente: scegli **Ulteriori informazioni → Esegui comunque**.
Servono i permessi di amministratore per leggere direttamente dischi e chiavette.

Dalla versione 2.0 il programma si aggiorna da solo: all'avvio controlla questa pagina
e propone di installare la nuova versione con un clic.

## Cosa sa fare

- **File cancellati con nomi e cartelle originali**: NTFS, FAT12/16/32, exFAT, ext2/3/4 (Linux, NAS), HFS+ (Mac).
- **Cestino svuotato**: i file tornano con il nome e il percorso che avevano prima di essere cestinati.
- **Dischi formattati**: ricostruisce nomi e cartelle dalle strutture precedenti (MFT di NTFS, cartelle FAT ed exFAT).
- **Partizioni cancellate** o tabella delle partizioni danneggiata.
- **Scansione profonda** di oltre 40 formati: JPG, PNG, HEIC, RAW delle fotocamere (CR2, CR3, NEF, ARW, DNG, ORF, RW2, RAF…), MP4, MOV, AVI, MKV, MTS, Insta360, PDF, Office, OpenDocument, MP3, FLAC, ZIP, RAR, 7z e altri.
- **Verifica del contenuto**: le foto JPEG vengono decodificate per controllare che siano integre; documenti e video vengono controllati nella struttura.
- **Foto frammentate**: le JPEG divise in più pezzi sul disco vengono ricomposte.
- **Versioni precedenti di Windows** (copie shadow / punti di ripristino).
- **Copia di sicurezza di dischi danneggiati**, con rilettura delle zone difficili, e analisi dei file immagine (.img, .dd, .iso, .vhd, .vhdx).
- **Riparazione di video MP4/MOV** senza indice (H.264 e H.265) partendo da un video sano dello stesso dispositivo.
- Pausa, ripresa e scansioni salvate; anteprime di foto, RAW, video e PDF; filtri per cartella, data, fotocamera e doppioni; rapporto finale in HTML e CSV.
- Interfaccia in italiano e inglese.

Il programma legge soltanto: non scrive mai sul dispositivo analizzato e non permette di
salvare i file recuperati sullo stesso disco.

## Limiti

- Sugli **SSD con TRIM attivo** Windows fa azzerare i dati cancellati: spesso non c'è più nulla da recuperare.
- **APFS** (Mac recenti) non è supportato: per quei dischi resta la scansione profonda.
- I video grandi e frammentati possono essere recuperati solo in parte.

## Compilazione

Serve Go 1.22 o successivo (nessuna dipendenza esterna). Le istruzioni complete sono in
[COMPILARE.txt](COMPILARE.txt).

```sh
GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -H windowsgui" -o dist/RecuperaFile.exe .
makensis installer.nsi
```

## Pubblicare un aggiornamento

1. Aumenta `appVersion` in `main.go`, `VERSIONE` in `installer.nsi` e la versione in `winres/app.rc`
   (poi rigenera `rsrc_windows_amd64.syso`, vedi COMPILARE.txt).
2. Scrivi le novità in `note-versioni/vX.Y.Z.md`.
3. Carica le modifiche su `main`, poi su GitHub apri **Actions → Pubblica versione → Run workflow**
   (in alternativa carica il tag: `git tag vX.Y.Z && git push origin vX.Y.Z`).

La procedura in `.github/workflows/release.yml` compila il programma, crea l'installer,
calcola l'hash e pubblica la release. Il programma installa l'aggiornamento solo se l'hash
del file scaricato corrisponde.
