// Butler planning chat strings (#592, ADR-0062): the Campaign screen's Planning
// tab (threads, message pane, composer, exchange errors), the Planning Call bar
// (ADR-0074) and the Setup screen's two model choices, for the planning chat and
// for planning calls. `en` is the key source of truth; `de` must cover every key
// (compile-checked in i18n/index.tsx). "GM" and product names (Butler, Groq)
// stay untranslated; tool names are wire values and ride in as {tool}.

export const en = {
  // ── Campaign screen: tab + lede ──────────────────────────────────────────
  "chat.tabPlanning": "Planning",
  "chat.ledePlanning":
    "Plan and configure your campaign with your Butler. It can search transcripts, your wiki, and the web, create and edit NPCs, manage scenes and settings — conversations stay saved with the campaign.",

  // ── Thread list ──────────────────────────────────────────────────────────
  "chat.threadsAria": "Planning conversations",
  "chat.newThread": "New conversation",
  "chat.untitledThread": "Untitled conversation",
  // A conversation a Planning Call open to everyone has written to (ADR-0074):
  // the badge on its row, and the line above its messages. The badge names
  // what the conversation holds; it does not say a call is open now.
  "chat.openCallBadge": "From an open call",
  "chat.openCallNote":
    "This conversation holds speech from a voice call that was open to everyone. It is exported only together with the session history.",
  "chat.threadsEmpty": "No conversations yet. Ask the Butler something and one starts.",
  "chat.threadsLoadError": "Couldn't load conversations",
  "chat.threadLoadError": "Couldn't load this conversation",
  "chat.createError": "Couldn't start a conversation: {message}",
  // Under 720px the rail is a sheet behind this button.
  "chat.threadsButton": "Conversations ({count})",
  "chat.threadsSheetTitle": "Conversations",
  "chat.threadSearchLabel": "Search conversations",
  "chat.threadSearchPlaceholder": "Search by title",
  "chat.threadSearchEmpty": "No conversation title matches “{query}”.",
  "chat.groupToday": "Today",
  "chat.groupWeek": "Last 7 days",
  "chat.groupEarlier": "Earlier",
  "chat.threadActionsAria": "Actions for “{name}”",
  "chat.renameAction": "Rename",
  "chat.deleteAction": "Delete…",
  "chat.renameInputAria": "Conversation name",
  "chat.renameSaveAria": "Save name",
  "chat.renameCancelAria": "Cancel renaming",
  "chat.renameError": "Couldn't rename: {message}",
  "chat.deleteTitle": "Delete “{name}”?",
  "chat.deleteBody": "This permanently deletes the conversation and all its messages. This can't be undone.",
  "chat.deleteConfirm": "Delete conversation",
  "chat.deleteError": "Couldn't delete: {message}",
  "chat.threadGone": "That conversation no longer exists.",

  // ── Starters: what the Butler can do, for a conversation with no messages ─
  "chat.startersTitle": "What can the Butler do?",
  "chat.startersLede":
    "It looks things up in your session transcripts and World wiki (plus the web), can directly configure NPCs, tool grants, scenes, and settings, or file wiki suggestions for you to approve. Start with one of these, or ask anything.",
  // What a Campaign Guest reads instead: the campaign is not theirs, and wiki
  // suggestions go to its GM.
  "chat.startersLedeGuest":
    "It looks things up in this campaign before it answers. Start with one of these, or ask anything.",
  "chat.starterRecap": "Recap the last session",
  "chat.starterRecapTool": "Session recap",
  "chat.starterLooseEnds": "What loose ends are still open?",
  "chat.starterLooseEndsTool": "Transcript search",
  // A label ending in … fills the composer with its prefill for the GM to finish.
  "chat.starterKnow": "What do the players know about …?",
  "chat.starterKnowPrefill": "What do the players know about ",
  "chat.starterKnowTool": "Wiki lookup",
  "chat.starterLastSeen": "When did we last see …?",
  "chat.starterLastSeenPrefill": "When did we last see ",
  "chat.starterLastSeenTool": "Appearances index",
  "chat.starterHooks": "Draft three hooks for next session",
  "chat.starterHooksTool": "Your campaign so far",
  "chat.starterNote": "Note this down for the wiki: …",
  "chat.starterNotePrefill": "Note this down for the wiki: ",
  "chat.starterNoteTool": "Wiki suggestion",
  "chat.starterFills": "Fills in the message for you to finish",

  // ── Message pane ─────────────────────────────────────────────────────────
  "chat.messagesAria": "Messages",
  "chat.roleUser": "You",
  "chat.roleAssistant": "Butler",
  "chat.working": "The Butler is writing…",
  "chat.replyDone": "The Butler has replied.",
  "chat.toolsAria": "What the Butler looked up",
  "chat.toolChip": "Used {tool}",
  "chat.toolChipError": "{tool} failed",
  // Friendly names for the planning belt's tools (internal/planchat/tools*.go);
  // an unknown wire name falls back to de-snake_cased text in the component.
  "chat.toolSearchTranscripts": "transcript search",
  "chat.toolFindNode": "wiki lookup",
  "chat.toolAppearancesOf": "appearances index",
  "chat.toolProposeKnowledge": "wiki suggestion",
  "chat.toolProposeTheme": "theme proposal",
  "chat.toolRecap": "session recap",
  "chat.toolWebSearch": "web search",
  "chat.toolListScenes": "scenes list",
  "chat.toolPrepareScene": "scene update",
  "chat.toolDeleteScene": "delete scene",
  "chat.toolListAgents": "cast list",
  "chat.toolListVoices": "voice catalog",
  "chat.toolCreateNpc": "create NPC",
  "chat.toolUpdateAgent": "update agent",
  "chat.toolDeleteAgent": "delete NPC",
  "chat.toolSetToolGrant": "tool grant update",
  "chat.toolGetCampaign": "campaign settings",
  "chat.toolUpdateCampaign": "update campaign",
  "chat.toolCreateNode": "create wiki entry",
  "chat.toolUpdateNode": "update wiki entry",
  "chat.toolDeleteNode": "delete wiki entry",
  "chat.toolManageEdge": "wiki relationship",
  "chat.toolListCharacters": "player characters",
  "chat.toolCreateCharacter": "create character",
  "chat.toolUpdateCharacter": "update character",
  "chat.toolDeleteCharacter": "delete character",
  "chat.suggestionFiled": "Suggestion filed",
  "chat.suggestionReview": "Review",
  "chat.suggestionReviewAria": "Review the suggestion in Suggestions",
  "chat.copy": "Copy",
  "chat.copied": "Copied",
  "chat.copyAria": "Copy this reply as Markdown",
  "chat.copyAll": "Copy all",
  "chat.copyAllAria": "Copy the entire conversation as Markdown",
  "chat.copyingAll": "Copying…",
  "chat.copyCode": "Copy code",
  "chat.copyFailed": "Couldn't copy to the clipboard.",
  "chat.jumpLatest": "Jump to latest",
  "chat.stopped": "Stopped — this reply is incomplete.",
  "chat.incomplete": "Incomplete — the reply broke off here.",
  "chat.notSent": "Not sent",
  "chat.replyingIn": "The Butler is replying in “{title}”.",
  "chat.replyingInOpen": "Open it",

  // ── Composer ─────────────────────────────────────────────────────────────
  "chat.inputAria": "Message to the Butler",
  "chat.inputPlaceholder": "Ask your Butler — recaps, loose ends, what the players know…",
  "chat.send": "Send",
  "chat.stop": "Stop",
  "chat.stopAria": "Stop the Butler's reply",
  "chat.counter": "{count} / {max}",
  "chat.tooLong": "{over} characters too long — the limit is {max}. Shorten the message to send it.",
  "chat.sendHint": "Enter sends · Shift+Enter starts a new line",
  // The footer under the composer: which model answers, and where to change it.
  "chat.answeringWith": "Answering with {provider} · {model}",
  "chat.changeModel": "Change",
  "chat.changeModelAria": "Change the planning chat model in Setup",
  // The standing notice above the composer when the chat's model has no key.
  // Shown BEFORE anything is sent, so it is not the after-a-failure wording of
  // chat.errNoKey ("…then try again").
  "chat.noKeyNotice": "The planning chat has no AI model key yet. Add one in Setup.",

  // ── Exchange errors (mapped from the Connect error code) ─────────────────
  // A localized heading per kind; under it the server's own sentence, or the
  // fallback body when the server said nothing.
  "chat.errAllowanceTitle": "Included usage used up",
  "chat.errAllowance":
    "This month's included usage is used up. The planning chat is paused until it resets at the start of next month.",
  "chat.errNoKeyTitle": "No AI model key for the planning chat",
  "chat.errNoKey": "No AI model key is set up for the planning chat. Add one in Setup, then try again.",
  "chat.errProviderTitle": "The AI provider couldn't answer",
  "chat.errGenericTitle": "The Butler couldn't answer",
  "chat.errGeneric": "That didn't go through — the Butler couldn't answer. Please try again.",
  "chat.openSetup": "Open Setup",
  "chat.retry": "Try again",

  // ── Setup screen: the planning chat model choice (ADR-0062) ──────────────
  "chat.configSlotName": "Planning chat",
  "chat.configSlotDesc":
    "The model behind the Butler's planning chat. Voice sessions keep their own model — this changes nothing at the table.",
  "chat.configProviderAria": "Planning chat provider",
  "chat.configSameAsVoice": "Same as voice ({provider} / {model})",
  "chat.configSameAsVoiceBare": "Same as voice",
  "chat.configOptionOwnKey": "{provider} · your key",
  "chat.configOptionIncluded": "{provider} · included",
  "chat.configOptionNeedsKey": "{provider} · needs a key",
  "chat.configAnswersWith": "Answers with {provider} / {model}",
  "chat.configKeyChat": "On a key saved for the chat only (ends in {last4}).",
  "chat.configKeyProvider": "On your {provider} key (ends in {last4}).",
  "chat.configKeyPlatform": "Included with your plan.",
  "chat.configKeyNone":
    "No {provider} key is available, so the planning chat can't answer yet. Add a key to use it.",
  "chat.configChainVoice": "You haven't picked a separate chat model, so it follows your voice model.",
  "chat.configChainDefault":
    "You haven't picked a chat model or a voice model, so the chat uses the platform default.",
  "chat.configSeparateKey": "Use a separate key for the chat",
  "chat.configPasteKey": "Paste your {provider} API key",
  "chat.configKeyAria": "{provider} key for the planning chat",
  "chat.configKeyHint": "Saved for the planning chat only. Your voice model stays as it is.",
  "chat.configResetDropsKey": "Saving this also removes the key saved for the chat.",
  "chat.configUnsaved": "Not saved yet.",
  "chat.configSave": "Save chat model",
  "chat.configLoadError": "Couldn't load the planning chat model: {message}",

  // ── Planning Call: talking to the Butler in a voice channel (ADR-0074) ───
  // The bar above the composer. A Planning Call is not a Voice Session: the
  // copy says "call" and never "session".
  "chat.callStart": "Talk to the Butler",
  "chat.callDialogTitle": "Start a voice call",
  "chat.callDialogBody":
    "The Butler joins the voice channel and answers this conversation out loud. What is said to it and what it answers is saved here, in this conversation.",
  "chat.callChannelsError": "Couldn't load the voice channels: {message}",
  "chat.callOpenToAll": "Let everyone in the channel talk to the Butler",
  "chat.callOpenToAllHint":
    "Off: only you are heard. On: anyone in the channel, bots included, can ask what you can ask, GM-only entries included, and everyone hears the answers. Everything said in the channel is transcribed and saved in this conversation. While the call is open to everyone, the Butler prepares a scene only when you alone asked for it.",
  "chat.callStartConfirm": "Start call",
  "chat.callStop": "End call",
  "chat.callBadge": "Voice call",
  // {channel} is the voice channel's name, or chat.callChannelFallback when
  // the channel list does not know it.
  "chat.callConnecting": "Joining {channel}…",
  "chat.callWaitingGm": "Waiting for you in {channel}",
  "chat.callWaitingAnyone": "Waiting for someone in {channel}",
  "chat.callLive": "In a call in {channel}",
  "chat.callChannelFallback": "the voice channel",
  // What the Butler is doing in a live call, as the server reports it: it has
  // heard something and has no answer text yet, or it is answering.
  "chat.callThinking": "The Butler is thinking…",
  "chat.callAnswering": "The Butler is answering…",
  "chat.callLiveOpen": "Everyone in the channel can talk to the Butler.",
  "chat.callElsewhere": "A voice call is running in another conversation.",
  "chat.callElsewhereCampaign": "A voice call is running in another campaign.",
  "chat.callTypingPaused": "Sending is paused while the call runs in this conversation.",
  "chat.callSessionLive": "A Voice Session is live. End it before starting a call.",
  "chat.callWaitReply": "Wait for the Butler's reply before starting a call.",
  "chat.callStartError": "Couldn't start the call: {message}",
  "chat.callStopError": "Couldn't end the call: {message}",
  // Why a call ended (planningCallReason.ts maps the server's code to a key).
  "chat.callEndedStopped": "Call ended.",
  "chat.callEndedIdle": "Call ended: nobody spoke for a while.",
  "chat.callEndedSpend": "Call ended: the estimated spend reached your spending limit.",
  "chat.callEndedAllowance": "Call ended: this month's included usage is used up.",
  "chat.callEndedPlatform": "Call ended: this server's AI budget for the month is used up.",
  "chat.callEndedModel": "Call ended: the planning voice model has no usable key. Check it in Setup.",
  "chat.callEndedConnection": "Call ended: the voice connection to Discord was lost.",
  "chat.callEndedCapacity": "Call ended: the voice server ran out of headroom.",
  "chat.callEndedFailed": "Call ended with an error: {detail}",
  "chat.callEndedFailedBare": "Call ended with an error.",
  // Refusals the server marks with a reason (startStopError.ts maps them).
  "chat.errPlanningCallLive": "A voice call is running in this conversation. End it first.",
  "chat.errNoPlanningCall": "No voice call is running.",
  "chat.errThreadGuestOwned": "This conversation belongs to a guest. Start the call from one of your own.",

  // ── Setup screen: the Planning Voice Model choice (ADR-0074) ─────────────
  "chat.pvKind": "Planning voice model",
  "chat.pvSlotName": "Planning call",
  "chat.pvSlotDesc":
    "The model that answers when you talk to the Butler in a planning call. A faster model shortens the wait.",
  "chat.pvProviderAria": "Planning voice provider",
  "chat.pvSameAsChat": "Same as planning chat ({provider} / {model})",
  "chat.pvSameAsChatBare": "Same as planning chat",
  "chat.pvOptionNoKey": "{provider} · no key available",
  "chat.pvKeyNone":
    "No {provider} key is available, so the Butler can't answer in a planning call yet. Add a {provider} key or pick another model.",
  "chat.pvChainChat": "You haven't picked a separate model for calls, so they use the planning chat's model.",
  "chat.pvSave": "Save planning voice model",
} as const;

export const de: Record<keyof typeof en, string> = {
  // ── Campaign screen: tab + lede ──────────────────────────────────────────
  "chat.tabPlanning": "Planung",
  "chat.ledePlanning":
    "Plane und konfiguriere deine Kampagne mit deinem Butler. Er kann Mitschriften, dein Wiki und das Web durchsuchen, NPCs anlegen und anpassen sowie Szenen und Einstellungen verwalten — Unterhaltungen bleiben bei der Kampagne gespeichert.",

  // ── Thread list ──────────────────────────────────────────────────────────
  "chat.threadsAria": "Planungs-Unterhaltungen",
  "chat.newThread": "Neue Unterhaltung",
  "chat.untitledThread": "Unbenannte Unterhaltung",
  "chat.openCallBadge": "Aus offenem Anruf",
  "chat.openCallNote":
    "Diese Unterhaltung enthält Gesprochenes aus einem Sprachanruf, der für alle offen war. Sie wird nur zusammen mit dem Session-Verlauf exportiert.",
  "chat.threadsEmpty": "Noch keine Unterhaltungen. Frag den Butler etwas, dann beginnt eine.",
  "chat.threadsLoadError": "Unterhaltungen konnten nicht geladen werden",
  "chat.threadLoadError": "Diese Unterhaltung konnte nicht geladen werden",
  "chat.createError": "Unterhaltung konnte nicht gestartet werden: {message}",
  "chat.threadsButton": "Unterhaltungen ({count})",
  "chat.threadsSheetTitle": "Unterhaltungen",
  "chat.threadSearchLabel": "Unterhaltungen durchsuchen",
  "chat.threadSearchPlaceholder": "Nach Titel suchen",
  "chat.threadSearchEmpty": "Kein Titel passt zu „{query}“.",
  "chat.groupToday": "Heute",
  "chat.groupWeek": "Letzte 7 Tage",
  "chat.groupEarlier": "Älter",
  "chat.threadActionsAria": "Aktionen für „{name}“",
  "chat.renameAction": "Umbenennen",
  "chat.deleteAction": "Löschen…",
  "chat.renameInputAria": "Name der Unterhaltung",
  "chat.renameSaveAria": "Namen speichern",
  "chat.renameCancelAria": "Umbenennen abbrechen",
  "chat.renameError": "Umbenennen fehlgeschlagen: {message}",
  "chat.deleteTitle": "„{name}“ löschen?",
  "chat.deleteBody":
    "Das löscht die Unterhaltung und alle ihre Nachrichten endgültig. Das lässt sich nicht rückgängig machen.",
  "chat.deleteConfirm": "Unterhaltung löschen",
  "chat.deleteError": "Löschen fehlgeschlagen: {message}",
  "chat.threadGone": "Diese Unterhaltung gibt es nicht mehr.",

  // ── Starters ─────────────────────────────────────────────────────────────
  "chat.startersTitle": "Was kann der Butler?",
  "chat.startersLede":
    "Er kann in Mitschriften, im Welt-Wiki und im Web nachschlagen — und direkt NPCs, Tool-Rechte, Szenen, Wiki-Einträge und Kampagneneinstellungen anlegen oder ändern. Fang mit einer dieser Fragen an oder frag einfach.",
  "chat.startersLedeGuest":
    "Er schlägt in dieser Kampagne nach, bevor er antwortet. Fang mit einer dieser Fragen an oder frag einfach.",
  "chat.starterRecap": "Fass die letzte Session zusammen",
  "chat.starterRecapTool": "Session-Recap",
  "chat.starterLooseEnds": "Welche offenen Fäden gibt es noch?",
  "chat.starterLooseEndsTool": "Mitschrift-Suche",
  "chat.starterKnow": "Was wissen die Spieler über …?",
  "chat.starterKnowPrefill": "Was wissen die Spieler über ",
  "chat.starterKnowTool": "Wiki-Suche",
  "chat.starterLastSeen": "Wann haben wir zuletzt … gesehen?",
  "chat.starterLastSeenPrefill": "Wann haben wir zuletzt ",
  "chat.starterLastSeenTool": "Auftritts-Index",
  "chat.starterHooks": "Entwirf drei Aufhänger für die nächste Session",
  "chat.starterHooksTool": "Deine Kampagne bisher",
  "chat.starterNote": "Notier das fürs Wiki: …",
  "chat.starterNotePrefill": "Notier das fürs Wiki: ",
  "chat.starterNoteTool": "Wiki-Vorschlag",
  "chat.starterFills": "Füllt die Nachricht vor, du schreibst sie zu Ende",

  // ── Message pane ─────────────────────────────────────────────────────────
  "chat.messagesAria": "Nachrichten",
  "chat.roleUser": "Du",
  "chat.roleAssistant": "Butler",
  "chat.working": "Der Butler schreibt…",
  "chat.replyDone": "Der Butler hat geantwortet.",
  "chat.toolsAria": "Was der Butler nachgeschlagen hat",
  "chat.toolChip": "{tool} verwendet",
  "chat.toolChipError": "{tool} fehlgeschlagen",
  "chat.toolSearchTranscripts": "Mitschrift-Suche",
  "chat.toolFindNode": "Wiki-Suche",
  "chat.toolAppearancesOf": "Auftritts-Index",
  "chat.toolProposeKnowledge": "Wiki-Vorschlag",
  "chat.toolProposeTheme": "Theme-Entwurf",
  "chat.toolRecap": "Session-Recap",
  "chat.toolWebSearch": "Websuche",
  "chat.toolListScenes": "Szenenliste",
  "chat.toolPrepareScene": "Szene speichern",
  "chat.toolDeleteScene": "Szene löschen",
  "chat.toolListAgents": "Besetzung",
  "chat.toolListVoices": "Stimmenkatalog",
  "chat.toolCreateNpc": "NPC anlegen",
  "chat.toolUpdateAgent": "Agent bearbeiten",
  "chat.toolDeleteAgent": "NPC löschen",
  "chat.toolSetToolGrant": "Tool-Recht ändern",
  "chat.toolGetCampaign": "Kampagneneinstellungen",
  "chat.toolUpdateCampaign": "Kampagne aktualisieren",
  "chat.toolCreateNode": "Wiki-Eintrag anlegen",
  "chat.toolUpdateNode": "Wiki-Eintrag bearbeiten",
  "chat.toolDeleteNode": "Wiki-Eintrag löschen",
  "chat.toolManageEdge": "Wiki-Beziehung",
  "chat.toolListCharacters": "Spielercharaktere",
  "chat.toolCreateCharacter": "Charakter anlegen",
  "chat.toolUpdateCharacter": "Charakter bearbeiten",
  "chat.toolDeleteCharacter": "Charakter löschen",
  "chat.suggestionFiled": "Vorschlag eingereicht",
  "chat.suggestionReview": "Prüfen",
  "chat.suggestionReviewAria": "Den Vorschlag unter Vorschläge prüfen",
  "chat.copy": "Kopieren",
  "chat.copied": "Kopiert",
  "chat.copyAria": "Diese Antwort als Markdown kopieren",
  "chat.copyAll": "Alles kopieren",
  "chat.copyAllAria": "Die gesamte Unterhaltung als Markdown kopieren",
  "chat.copyingAll": "Kopiere…",
  "chat.copyCode": "Code kopieren",
  "chat.copyFailed": "Kopieren in die Zwischenablage fehlgeschlagen.",
  "chat.jumpLatest": "Zum Neuesten",
  "chat.stopped": "Angehalten — diese Antwort ist unvollständig.",
  "chat.incomplete": "Unvollständig — die Antwort ist hier abgebrochen.",
  "chat.notSent": "Nicht gesendet",
  "chat.replyingIn": "Der Butler antwortet gerade in „{title}“.",
  "chat.replyingInOpen": "Öffnen",

  // ── Composer ─────────────────────────────────────────────────────────────
  "chat.inputAria": "Nachricht an den Butler",
  "chat.inputPlaceholder": "Frag deinen Butler — Recaps, offene Fäden, was die Spieler wissen…",
  "chat.send": "Senden",
  "chat.stop": "Stopp",
  "chat.stopAria": "Die Antwort des Butlers anhalten",
  "chat.counter": "{count} / {max}",
  "chat.tooLong": "{over} Zeichen zu lang — erlaubt sind {max}. Kürze die Nachricht, um sie zu senden.",
  "chat.sendHint": "Enter sendet · Shift+Enter macht eine neue Zeile",
  "chat.answeringWith": "Antwortet mit {provider} · {model}",
  "chat.changeModel": "Ändern",
  "chat.changeModelAria": "Modell für den Planungs-Chat in der Einrichtung ändern",
  "chat.noKeyNotice": "Der Planungs-Chat hat noch keinen KI-Modell-Schlüssel. Füge in der Einrichtung einen hinzu.",

  // ── Exchange errors ──────────────────────────────────────────────────────
  "chat.errAllowanceTitle": "Inklusives Kontingent aufgebraucht",
  "chat.errAllowance":
    "Das inklusive Kontingent für diesen Monat ist aufgebraucht. Der Planungs-Chat pausiert, bis es zu Anfang des nächsten Monats zurückgesetzt wird.",
  "chat.errNoKeyTitle": "Kein KI-Modell-Schlüssel für den Planungs-Chat",
  "chat.errNoKey":
    "Für den Planungs-Chat ist kein KI-Modell-Schlüssel hinterlegt. Füge in der Einrichtung einen hinzu und versuch es dann noch einmal.",
  "chat.errProviderTitle": "Der KI-Anbieter konnte nicht antworten",
  "chat.errGenericTitle": "Der Butler konnte nicht antworten",
  "chat.errGeneric": "Das hat nicht geklappt — der Butler konnte nicht antworten. Bitte versuch es noch einmal.",
  "chat.openSetup": "Einrichtung öffnen",
  "chat.retry": "Erneut versuchen",

  // ── Setup screen: the planning chat model choice ─────────────────────────
  "chat.configSlotName": "Planungs-Chat",
  "chat.configSlotDesc":
    "Das Modell hinter dem Planungs-Chat des Butlers. Voice-Sessions behalten ihr eigenes Modell — am Tisch ändert sich nichts.",
  "chat.configProviderAria": "Anbieter für den Planungs-Chat",
  "chat.configSameAsVoice": "Wie das Sprachmodell ({provider} / {model})",
  "chat.configSameAsVoiceBare": "Wie das Sprachmodell",
  "chat.configOptionOwnKey": "{provider} · dein Schlüssel",
  "chat.configOptionIncluded": "{provider} · inklusive",
  "chat.configOptionNeedsKey": "{provider} · braucht einen Schlüssel",
  "chat.configAnswersWith": "Antwortet mit {provider} / {model}",
  "chat.configKeyChat": "Mit einem nur für den Chat gespeicherten Schlüssel (endet auf {last4}).",
  "chat.configKeyProvider": "Mit deinem {provider}-Schlüssel (endet auf {last4}).",
  "chat.configKeyPlatform": "In deinem Tarif enthalten.",
  "chat.configKeyNone":
    "Es ist kein {provider}-Schlüssel verfügbar, deshalb kann der Planungs-Chat noch nicht antworten. Füge einen Schlüssel hinzu.",
  "chat.configChainVoice":
    "Du hast kein eigenes Chat-Modell gewählt, deshalb folgt der Chat deinem Sprachmodell.",
  "chat.configChainDefault":
    "Du hast weder ein Chat-Modell noch ein Sprachmodell gewählt, deshalb nutzt der Chat den Plattform-Standard.",
  "chat.configSeparateKey": "Eigenen Schlüssel für den Chat verwenden",
  "chat.configPasteKey": "Füge deinen {provider}-API-Schlüssel ein",
  "chat.configKeyAria": "{provider}-Schlüssel für den Planungs-Chat",
  "chat.configKeyHint": "Wird nur für den Planungs-Chat gespeichert. Dein Sprachmodell bleibt, wie es ist.",
  "chat.configResetDropsKey": "Beim Speichern wird auch der für den Chat gespeicherte Schlüssel entfernt.",
  "chat.configUnsaved": "Noch nicht gespeichert.",
  "chat.configSave": "Chat-Modell speichern",
  "chat.configLoadError": "Das Modell für den Planungs-Chat konnte nicht geladen werden: {message}",

  // ── Planning Call ────────────────────────────────────────────────────────
  "chat.callStart": "Mit dem Butler sprechen",
  "chat.callDialogTitle": "Sprachanruf starten",
  "chat.callDialogBody":
    "Der Butler kommt in den Sprachkanal und antwortet in dieser Unterhaltung mündlich. Was ihm gesagt wird und was er antwortet, wird hier in der Unterhaltung gespeichert.",
  "chat.callChannelsError": "Die Sprachkanäle konnten nicht geladen werden: {message}",
  "chat.callOpenToAll": "Alle im Kanal dürfen mit dem Butler sprechen",
  "chat.callOpenToAllHint":
    "Aus: Nur du wirst gehört. An: Alle im Kanal, auch Bots, können fragen, was du fragen kannst, auch nach Einträgen nur für GM, und alle hören die Antworten. Alles, was im Kanal gesagt wird, wird transkribiert und in dieser Unterhaltung gespeichert. Solange der Anruf für alle offen ist, bereitet der Butler eine Szene nur vor, wenn du allein darum gebeten hast.",
  "chat.callStartConfirm": "Anruf starten",
  "chat.callStop": "Anruf beenden",
  "chat.callBadge": "Sprachanruf",
  "chat.callConnecting": "Tritt {channel} bei…",
  "chat.callWaitingGm": "Wartet in {channel} auf dich",
  "chat.callWaitingAnyone": "Wartet in {channel} auf jemanden",
  "chat.callLive": "Im Anruf in {channel}",
  "chat.callChannelFallback": "dem Sprachkanal",
  "chat.callThinking": "Der Butler denkt nach…",
  "chat.callAnswering": "Der Butler antwortet…",
  "chat.callLiveOpen": "Alle im Kanal können mit dem Butler sprechen.",
  "chat.callElsewhere": "In einer anderen Unterhaltung läuft ein Sprachanruf.",
  "chat.callElsewhereCampaign": "In einer anderen Kampagne läuft ein Sprachanruf.",
  "chat.callTypingPaused": "Senden ist pausiert, solange der Anruf in dieser Unterhaltung läuft.",
  "chat.callSessionLive": "Eine Voice Session läuft. Beende sie, bevor du einen Anruf startest.",
  "chat.callWaitReply": "Warte die Antwort des Butlers ab, bevor du einen Anruf startest.",
  "chat.callStartError": "Der Anruf konnte nicht gestartet werden: {message}",
  "chat.callStopError": "Der Anruf konnte nicht beendet werden: {message}",
  "chat.callEndedStopped": "Anruf beendet.",
  "chat.callEndedIdle": "Anruf beendet: Eine Weile hat niemand gesprochen.",
  "chat.callEndedSpend": "Anruf beendet: Die geschätzten Ausgaben haben dein Ausgabenlimit erreicht.",
  "chat.callEndedAllowance": "Anruf beendet: Das inklusive Kontingent für diesen Monat ist aufgebraucht.",
  "chat.callEndedPlatform": "Anruf beendet: Das KI-Budget dieses Servers für diesen Monat ist aufgebraucht.",
  "chat.callEndedModel":
    "Anruf beendet: Für das Modell der Planungsanrufe gibt es keinen nutzbaren Schlüssel. Prüfe es in der Einrichtung.",
  "chat.callEndedConnection": "Anruf beendet: Die Sprachverbindung zu Discord ist abgebrochen.",
  "chat.callEndedCapacity": "Anruf beendet: Dem Sprachserver gingen die Reserven aus.",
  "chat.callEndedFailed": "Anruf mit einem Fehler beendet: {detail}",
  "chat.callEndedFailedBare": "Anruf mit einem Fehler beendet.",
  "chat.errPlanningCallLive": "In dieser Unterhaltung läuft ein Sprachanruf. Beende ihn zuerst.",
  "chat.errNoPlanningCall": "Es läuft kein Sprachanruf.",
  "chat.errThreadGuestOwned": "Diese Unterhaltung gehört einem Gast. Starte den Anruf aus einer eigenen.",

  // ── Setup screen: the Planning Voice Model choice ────────────────────────
  "chat.pvKind": "Modell für Planungsanrufe",
  "chat.pvSlotName": "Planungsanruf",
  "chat.pvSlotDesc":
    "Das Modell, das antwortet, wenn du im Planungsanruf mit dem Butler sprichst. Ein schnelleres Modell verkürzt die Wartezeit.",
  "chat.pvProviderAria": "Anbieter für Planungsanrufe",
  "chat.pvSameAsChat": "Wie der Planungs-Chat ({provider} / {model})",
  "chat.pvSameAsChatBare": "Wie der Planungs-Chat",
  "chat.pvOptionNoKey": "{provider} · kein Schlüssel verfügbar",
  "chat.pvKeyNone":
    "Es ist kein {provider}-Schlüssel verfügbar, deshalb kann der Butler im Planungsanruf noch nicht antworten. Füge einen {provider}-Schlüssel hinzu oder wähle ein anderes Modell.",
  "chat.pvChainChat":
    "Du hast kein eigenes Modell für Anrufe gewählt, deshalb nutzen sie das Modell des Planungs-Chats.",
  "chat.pvSave": "Modell für Planungsanrufe speichern",
};
