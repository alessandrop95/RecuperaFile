#!/bin/bash
# ricompone ui/index.html da stile e corpo
cd "$(dirname "$0")"
python3 - <<'PY'
s=open('body.html').read()
head='<!DOCTYPE html>\n<html lang="it">\n<head>\n<meta charset="utf-8">\n<title>RecuperaFile</title>\n<meta name="viewport" content="width=device-width, initial-scale=1">\n<link rel="icon" href="/favicon.ico" sizes="any">\n<link rel="icon" type="image/svg+xml" href="/icon.svg">\n<link rel="icon" type="image/png" sizes="256x256" href="/icon-256.png">\n<link rel="apple-touch-icon" href="/icon-192.png">\n<link rel="manifest" href="/manifest.webmanifest">\n<meta name="theme-color" content="#0e6b63">\n'
css=open('base.css').read()+open('extra.css').read()+'</style>\n'
open('index.html','w').write(head+css+s)
PY
