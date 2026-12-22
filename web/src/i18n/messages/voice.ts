// Voice input (microphone dictation) and browser read-aloud strings.
// `en` is the key source of truth; `de` must cover every key (compile-checked).

export const en = {
  // — Microphone dictation (VoiceMicButton + useVoiceDictation) —
  "voice.dictateStart": "Dictate with microphone",
  "voice.dictateStop": "Stop dictating",
  "voice.dictateCancel": "Cancel dictation (Escape)",
  "voice.dictateRequesting": "Requesting microphone access…",
  "voice.dictateRecording": "Recording… click to stop or press Escape to cancel",
  "voice.dictateTranscribing": "Transcribing…",
  "voice.dictateMaxReached": "Maximum recording length ({seconds}s) reached — transcribing…",
  "voice.errPermissionDenied":
    "Microphone access was denied. Allow microphone access in your browser settings.",
  "voice.errNoDevice": "No microphone was found on this device.",
  "voice.errInsecureContext": "Microphone access requires a secure (HTTPS) connection.",
  "voice.errUnsupported": "Voice recording is not supported in this browser.",
  "voice.errEmptyRecording":
    "No speech was captured. Try speaking a bit louder or closer to the microphone.",
  "voice.errNotConfigured": "Speech-to-text is not configured for this table yet.",
  "voice.errRateLimited": "Too many voice requests right now. Please wait a moment.",
  "voice.errSpendCap": "Voice usage limit reached for this billing period.",
  "voice.errTranscribeFailed": "Couldn't transcribe audio: {message}",

  // — Browser read-aloud (ReadAloudButton + readAloud) —
  "voice.listenInBrowser": "Listen in browser",
  "voice.listenShort": "Listen",
  "voice.listenLoading": "Preparing audio…",
  "voice.listenStop": "Stop listening",
  "voice.listenStopShort": "Stop",
  "voice.listenAria": "Listen to {subject} in browser",
  "voice.errReadAloudNotConfigured": "Text-to-speech is not configured for this table yet.",
  "voice.errReadAloudFailed": "Couldn't read aloud: {message}",
  "voice.errAutoplayBlocked": "Browser blocked audio playback. Click Listen again to play.",
} as const;

export const de: Record<keyof typeof en, string> = {
  // — Mikrofon-Diktat —
  "voice.dictateStart": "Mit Mikrofon diktieren",
  "voice.dictateStop": "Diktat stoppen",
  "voice.dictateCancel": "Diktat abbrechen (Escape)",
  "voice.dictateRequesting": "Mikrofonzugriff wird angefordert…",
  "voice.dictateRecording": "Aufnahme läuft… zum Stoppen klicken oder Escape zum Abbrechen",
  "voice.dictateTranscribing": "Wird transkribiert…",
  "voice.dictateMaxReached": "Maximale Aufnahmedauer ({seconds} s) erreicht – wird transkribiert…",
  "voice.errPermissionDenied":
    "Mikrofonzugriff wurde verweigert. Bitte erlaube den Zugriff in den Browsereinstellungen.",
  "voice.errNoDevice": "Auf diesem Gerät wurde kein Mikrofon gefunden.",
  "voice.errInsecureContext": "Für den Mikrofonzugriff ist eine sichere Verbindung (HTTPS) erforderlich.",
  "voice.errUnsupported": "Sprachaufnahme wird von diesem Browser nicht unterstützt.",
  "voice.errEmptyRecording":
    "Es wurde keine Sprache erkannt. Sprich etwas lauter oder näher am Mikrofon.",
  "voice.errNotConfigured": "Spracherkennung ist für diesen Tisch noch nicht eingerichtet.",
  "voice.errRateLimited": "Zu viele Sprachanfragen auf einmal. Bitte warte einen Moment.",
  "voice.errSpendCap": "Das Sprachkontingent für diesen Abrechnungszeitraum ist aufgebraucht.",
  "voice.errTranscribeFailed": "Audio konnte nicht transkribiert werden: {message}",

  // — Im Browser vorlesen —
  "voice.listenInBrowser": "Im Browser anhören",
  "voice.listenShort": "Anhören",
  "voice.listenLoading": "Audio wird vorbereitet…",
  "voice.listenStop": "Wiedergabe stoppen",
  "voice.listenStopShort": "Stopp",
  "voice.listenAria": "{subject} im Browser anhören",
  "voice.errReadAloudNotConfigured": "Sprachausgabe ist für diesen Tisch noch nicht eingerichtet.",
  "voice.errReadAloudFailed": "Vorlesen fehlgeschlagen: {message}",
  "voice.errAutoplayBlocked":
    "Der Browser hat die Audiowiedergabe blockiert. Klicke erneut auf Anhören.",
};
