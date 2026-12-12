# WhatsApp MCP Server

Lets Claude search and read your personal WhatsApp messages, and send messages and files, over the Model Context Protocol (MCP).

It links to your WhatsApp account as a companion device, using [whatsmeow](https://github.com/tulir/whatsmeow). Messages are stored in a SQLite database on your own computer, and only go to Claude when it uses one of the tools.

This is a modified copy of [lharries/whatsapp-mcp](https://github.com/lharries/whatsapp-mcp) by Luke Harries (MIT licence). Changes from the original:

- **Connects again:** whatsmeow is updated, which fixes `websocket: close 1006 (abnormal closure): unexpected EOF`.
- **Real names on chats:** names come from your saved contacts, then WhatsApp profile names, then business names. Private IDs (`@lid`) are matched to phone numbers.
- **Phone number search:** people are found by phone number in any common format, even if their chat uses a private ID.
- **Media downloads work:** this fixes the 403 error, and files that share a name no longer get mixed up.
- **Sent messages are saved:** messages Claude sends appear in your local history.
- **Captions, replies, reactions, edits and deletions:** all are recorded and shown to Claude.
- **More kinds of message:** locations, contacts, polls, events, stickers and round video notes are recorded. Poll votes are not.
- **Names in groups:** people you've never messaged directly show by name, not number.
- **Name chats by asking:** for example, "that number is Pat".
- **Voice notes as text:** transcribed on your own computer and searchable. This is optional.
- **Who's waiting:** Claude can list the chats you haven't answered, or the people who haven't answered you.
- **Connection check:** Claude warns you if WhatsApp has been unlinked and newer messages may be missing.
- **Mac alerts:** a notification appears if WhatsApp is unlinked, or the bridge is getting out of date.
- **Messages can't be faked:** text written by other people is shown to Claude in quotes, so it can't be laid out to look like a message from someone else.
- **Correct times:** messages sort properly across clock changes, and show in your own time zone.
- **Locked-down API:** the bridge accepts connections only from the same computer, and only with a secret token.
- **Safer files:** files can only be sent from one outbox folder, and downloads can't be saved outside the store folder.
- **Starts at login:** a macOS launchd template is included.

> **Caution:** a message someone sends you could contain instructions aimed at Claude. Check anything it offers to send. See [the lethal trifecta](https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/).

## Setup (macOS)

### 1. Install the prerequisites

You need [Homebrew](https://brew.sh), and Apple's command line tools for the C compiler:

```bash
xcode-select --install
brew install go uv ffmpeg
```

FFmpeg is optional. It is only used to convert audio into WhatsApp voice messages.

### 2. Download and build

```bash
git clone https://github.com/jmurphylaois/whatsapp-mcp.git
cd whatsapp-mcp/whatsapp-bridge
go build -o whatsapp-bridge .
```

### 3. Link your phone

```bash
./whatsapp-bridge
```

On your phone, open **WhatsApp > Settings > Linked Devices > Link a Device** and scan the QR code. Leave the bridge running for a few minutes while your history downloads.

### 4. Connect Claude

**Claude Code:** from the top folder of this repo, run:

```bash
claude mcp add whatsapp -s user -- "$(which uv)" --directory "$(pwd)/whatsapp-mcp-server" run main.py
```

**Claude Desktop:** add this to `~/Library/Application Support/Claude/claude_desktop_config.json`, inside `mcpServers` if you already have one. Use the output of `which uv` and the full path to this repo:

```json
{
  "mcpServers": {
    "whatsapp": {
      "command": "/opt/homebrew/bin/uv",
      "args": ["--directory", "/full/path/to/whatsapp-mcp/whatsapp-mcp-server", "run", "main.py"]
    }
  }
}
```

Start a new Claude Code session, or restart Claude Desktop, then ask "list my recent WhatsApp chats".

### 5. Start the bridge at login (optional)

Link your phone first (step 3), because the background service can't show a QR code. Stop the bridge with **Ctrl+C**, then from the top folder of this repo run:

```bash
PLIST=~/Library/LaunchAgents/com.whatsapp-mcp.bridge.plist
mkdir -p ~/Library/LaunchAgents
sed -e "s|__REPO__|$(pwd)|g" -e "s|__HOME__|$HOME|g" launchd/whatsapp-bridge.plist.template > "$PLIST"
launchctl bootstrap gui/$(id -u) "$PLIST"
```

Check it (look for `state = running`):

```bash
launchctl print gui/$(id -u)/com.whatsapp-mcp.bridge | grep state
```

Stop it:

```bash
launchctl bootout gui/$(id -u)/com.whatsapp-mcp.bridge
```

Run only one copy of the bridge at a time.

### Sending files

Claude can only send files from your outbox folder, `~/WhatsAppOutbox`, which the bridge creates. Put a file there before asking Claude to send it.

To use a different folder, set `WHATSAPP_OUTBOX` to its full path when you start the bridge. For the login service, add it to the plist under `EnvironmentVariables`.

This limits the WhatsApp tools, not Claude as a whole: if Claude can also run commands on your computer, it could copy a file into the outbox itself.

### Updating the bridge

If the connection error comes back, WhatsApp has probably stopped accepting this version of whatsmeow. From `whatsapp-bridge`:

```bash
go get go.mau.fi/whatsmeow@latest && go mod tidy
go build -o whatsapp-bridge.new . && mv whatsapp-bridge.new whatsapp-bridge
launchctl kickstart -k gui/$(id -u)/com.whatsapp-mcp.bridge
```

If the build fails, whatsmeow's API has changed and `main.go` needs updating to match.

### Naming a person or group

Ask Claude, for example: "name +1 555 000 0002 Pat on WhatsApp". The name is stored only on your computer, and wins over the name WhatsApp has.

### Voice notes (optional)

Voice notes can be turned into text with [whisper.cpp](https://github.com/ggml-org/whisper.cpp). It runs on your computer, so the audio isn't sent anywhere. From `whatsapp-bridge`, install it and download a speech model (about 550 MB):

```bash
brew install whisper.cpp ffmpeg
mkdir -p models
curl -fL -o models/ggml-large-v3-turbo-q5_0.bin https://huggingface.co/ggerganov/whisper.cpp/resolve/main/ggml-large-v3-turbo-q5_0.bin
```

Then restart the bridge. It transcribes new voice notes as they arrive, and works through those from the last 60 days. Transcripts can contain mistakes, so check anything important against the recording.

To use another model, set `WHISPER_MODEL` to its full path. To turn transcription off, set `WHATSAPP_TRANSCRIBE=off`.

### Mac alerts and update checks

When the bridge runs as a login service, it shows a Mac notification if WhatsApp unlinks it, blocks it or stops accepting its version. The same problem is mentioned at most once a day.

Once a day the bridge asks Go's public module server (proxy.golang.org) for the newest whatsmeow version, and tells you if yours is more than 60 days behind. It sends nothing about you or your messages. It never updates itself: see "Updating the bridge". To turn the check off, set `WHATSAPP_UPDATE_CHECK=off`.

If no notifications appear, look for Script Editor in System Settings > Notifications and allow them.

### Edited and deleted messages

If someone edits a message, the new text replaces the old. If they delete it, your copy is kept, and Claude sees that the sender deleted it.

To erase deleted messages instead, set `WHATSAPP_ERASE_DELETED=on` when you start the bridge. Their text, transcript and media link are then removed for good. Files you had already downloaded, and quotes in other people's replies, are not removed.

Messages stored by an older version of the bridge don't have captions, replies or reactions. To get them, link your phone again so that WhatsApp sends its history. How far back that goes is up to WhatsApp.

### Running the tests

```bash
(cd whatsapp-bridge && go test .)
(cd whatsapp-mcp-server && uv run python -m unittest)
```

### Your private data

`whatsapp-bridge/store/` holds your WhatsApp login, all your messages, downloaded media and the API token, unencrypted. Only your user account can open it. Git ignores it. Never commit or share it.

## Architecture Overview

This application consists of two main components:

1. **Go WhatsApp Bridge** (`whatsapp-bridge/`): A Go application that connects to WhatsApp's web API, handles authentication via QR code, and stores message history in SQLite. It serves as the bridge between WhatsApp and the MCP server.

2. **Python MCP Server** (`whatsapp-mcp-server/`): A Python server implementing the Model Context Protocol (MCP), which provides standardized tools for Claude to interact with WhatsApp data and send/receive messages.

### Data Storage

- All message history is stored in a SQLite database within the `whatsapp-bridge/store/` directory
- The database maintains tables for chats and messages
- Messages are indexed for efficient searching and retrieval

## Usage

Once connected, you can interact with your WhatsApp contacts through Claude, leveraging Claude's AI capabilities in your WhatsApp conversations.

### MCP Tools

Claude can access the following tools to interact with WhatsApp:

- **search_contacts**: Search for contacts by name or phone number
- **list_messages**: Retrieve messages with optional filters and context
- **list_chats**: List available chats with metadata
- **get_chat**: Get information about a specific chat
- **get_direct_chat_by_contact**: Find a direct chat with a specific contact
- **get_contact_chats**: List all chats involving a specific contact
- **get_last_interaction**: Get the most recent message with a contact
- **get_message_context**: Retrieve context around a specific message
- **send_message**: Send a WhatsApp message to a specified phone number or group JID
- **send_file**: Send a file (image, video, raw audio, document) to a specified recipient
- **send_audio_message**: Send an audio file as a WhatsApp voice message (requires the file to be an .ogg opus file or ffmpeg must be installed)
- **name_chat**: Name a person or group, on this computer only
- **transcribe_voice_note**: Turn one voice note into text
- **list_unanswered_chats**: List chats waiting for a reply from you, or from them
- **get_connection_status**: Check whether WhatsApp is still linked and messages are arriving
- **download_media**: Download media from a WhatsApp message and get the local file path

### Media Handling Features

The MCP server supports both sending and receiving various media types:

#### Media Sending

You can send various media types to your WhatsApp contacts:

- **Images, Videos, Documents**: Use the `send_file` tool to share any supported media type.
- **Voice Messages**: Use the `send_audio_message` tool to send audio files as playable WhatsApp voice messages.
  - For optimal compatibility, audio files should be in `.ogg` Opus format.
  - With FFmpeg installed, the system will automatically convert other audio formats (MP3, WAV, etc.) to the required format.
  - Without FFmpeg, you can still send raw audio files using the `send_file` tool, but they won't appear as playable voice messages.

#### Media Downloading

By default, just the metadata of the media is stored in the local database. The message will indicate that media was sent. To access this media you need to use the download_media tool which takes the `message_id` and `chat_jid` (which are shown when printing messages containing the meda), this downloads the media and then returns the file path which can be then opened or passed to another tool.

## Technical Details

1. Claude sends requests to the Python MCP server
2. The MCP server queries the Go bridge for WhatsApp data or directly to the SQLite database
3. The Go accesses the WhatsApp API and keeps the SQLite database up to date
4. Data flows back through the chain to Claude
5. When sending messages, the request flows from Claude through the MCP server to the Go bridge and to WhatsApp

## Troubleshooting

- If you encounter permission issues when running uv, you may need to add it to your PATH or use the full path to the executable.
- Make sure both the Go application and the Python server are running for the integration to work properly.

### Authentication Issues

- **QR Code Not Displaying**: If the QR code doesn't appear, try restarting the authentication script. If issues persist, check if your terminal supports displaying QR codes.
- **WhatsApp Already Logged In**: If your session is already active, the Go bridge will automatically reconnect without showing a QR code.
- **Device Limit Reached**: WhatsApp limits the number of linked devices. If you reach this limit, you'll need to remove an existing device from WhatsApp on your phone (Settings > Linked Devices).
- **New messages stop appearing**: Ask Claude to check the WhatsApp connection. WhatsApp may have unlinked the bridge, which can happen after about 20 days. Stop the background service, run `./whatsapp-bridge` in a terminal, scan the QR code if one appears, then start the service again. If no QR code appears and it still doesn't work, see "WhatsApp Out of Sync" below.
- **"Missing or wrong API token"**: the bridge and the MCP server are out of step. Restart the bridge, then start a new Claude session.
- **No Messages Loading**: After initial authentication, it can take several minutes for your message history to load, especially if you have many chats.
- **WhatsApp Out of Sync**: If your WhatsApp messages get out of sync with the bridge, delete both database files (`whatsapp-bridge/store/messages.db` and `whatsapp-bridge/store/whatsapp.db`) and restart the bridge to re-authenticate.

For additional Claude Desktop integration troubleshooting, see the [MCP documentation](https://modelcontextprotocol.io/quickstart/server#claude-for-desktop-integration-issues). The documentation includes helpful tips for checking logs and resolving common issues.
