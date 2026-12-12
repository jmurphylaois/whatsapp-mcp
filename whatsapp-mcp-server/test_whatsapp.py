"""Run with: uv run python -m unittest"""
import json
import os
import shutil
import sqlite3
import tempfile
import threading
import unittest
from http.server import BaseHTTPRequestHandler, HTTPServer
from pathlib import Path
from unittest import mock

import whatsapp

# Pat's chat uses a private ID, Sam's a phone number, and both are in a group
PAT_PN, PAT_LID = "15550000002", "99900000002"
SAM_PN, SAM_LID = "353870000003", "99900000003"
GROUP = "15550000002-1600000000@g.us"


class WhatsAppTest(unittest.TestCase):
    def setUp(self):
        self.dir = Path(tempfile.mkdtemp())
        self.addCleanup(shutil.rmtree, self.dir)
        db = sqlite3.connect(self.dir / "messages.db")
        db.execute("CREATE TABLE chats (jid TEXT PRIMARY KEY, name TEXT, last_message_time TIMESTAMP)")
        db.execute("CREATE TABLE messages (id TEXT, chat_jid TEXT, sender TEXT, content TEXT,"
                   " timestamp TIMESTAMP, is_from_me BOOLEAN, media_type TEXT)")
        db.executemany("INSERT INTO chats VALUES (?, ?, ?)", [
            (f"{PAT_LID}@lid", "Pat", "2026-01-01 10:00:00+00:00"),
            (f"{SAM_PN}@s.whatsapp.net", "Sam", "2026-01-02 10:00:00+00:00"),
            (GROUP, "Club", "2026-01-03 10:00:00+00:00")])
        db.executemany("INSERT INTO messages VALUES (?, ?, ?, ?, ?, 0, '')", [
            ("1", f"{PAT_LID}@lid", PAT_LID, "direct", "2026-01-01 10:00:00+00:00"),
            ("2", f"{SAM_PN}@s.whatsapp.net", SAM_PN, "sam", "2026-01-02 10:00:00+00:00"),
            ("3", GROUP, f"{PAT_LID}@lid", "group one", "2026-01-03 09:00:00+00:00"),
            ("4", GROUP, PAT_PN, "group two", "2026-01-03 10:00:00+00:00")])
        db.commit()
        db.close()
        db = sqlite3.connect(self.dir / "whatsapp.db")
        db.execute("CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT UNIQUE NOT NULL)")
        db.executemany("INSERT INTO whatsmeow_lid_map VALUES (?, ?)", [(PAT_LID, PAT_PN), (SAM_LID, SAM_PN)])
        db.commit()
        db.close()
        (self.dir / "api_token").write_text("secret\n")
        for name, value in {"MESSAGES_DB_PATH": str(self.dir / "messages.db"),
                            "SESSION_DB_PATH": self.dir / "whatsapp.db",
                            "API_TOKEN_PATH": self.dir / "api_token"}.items():
            patch = mock.patch.object(whatsapp, name, value)
            patch.start()
            self.addCleanup(patch.stop)

    def test_search_by_phone_number(self):
        for query in (PAT_PN, "+1 (555) 000-0002", "+1 (555) 000‑0002", "5550000002", "pat"):
            found = whatsapp.search_contacts(query)
            self.assertEqual([(c.name, c.phone_number) for c in found], [("Pat", PAT_PN)], query)
        self.assertEqual([c.name for c in whatsapp.search_contacts("087 000 0003")], ["Sam"])
        self.assertEqual(whatsapp.search_contacts("+1 555 999 9999"), [])
        self.assertEqual([c.name for c in whatsapp.list_chats(query="+1 555 000 0002")][-1], "Pat")

    def test_direct_chat(self):
        for who in (PAT_PN, "+1 555-000-0002", PAT_LID, "5550000002"):
            self.assertEqual(whatsapp.get_direct_chat_by_contact(who).name, "Pat", who)
        self.assertEqual(whatsapp.get_direct_chat_by_contact("087 0000003").name, "Sam")
        self.assertIsNone(whatsapp.get_direct_chat_by_contact("0000"))
        # Fits more than one person, so it must not guess
        db = sqlite3.connect(self.dir / "messages.db")
        db.execute("INSERT INTO chats VALUES ('445550000002@s.whatsapp.net', 'Other', '2026-01-01 10:00:00+00:00')")
        db.commit()
        db.close()
        self.assertIsNone(whatsapp.get_direct_chat_by_contact("5550000002"))

    def test_messages_by_sender(self):
        for who in (PAT_PN, "+1 555 000 0002", f"{PAT_PN}@s.whatsapp.net", f"{PAT_LID}@lid"):
            text = whatsapp.list_messages(sender_phone_number=who, include_context=False)
            self.assertEqual([m in text for m in ("direct", "group one", "group two", "sam")],
                             [True, True, True, False], who)
            self.assertEqual(text.count("From: Pat:"), 3)

    def test_contact_chats_and_last_interaction(self):
        jid = f"{PAT_PN}@s.whatsapp.net"
        self.assertEqual([c.name for c in whatsapp.get_contact_chats(jid)], ["Club", "Pat"])
        self.assertIn("group two", whatsapp.get_last_interaction(jid))

    def test_without_last_message(self):
        chats = whatsapp.list_chats(include_last_message=False)
        self.assertEqual([c.name for c in chats], ["Club", "Sam", "Pat"])
        self.assertIsNone(chats[0].last_message)
        self.assertEqual(whatsapp.get_chat(GROUP, include_last_message=False).name, "Club")
        self.assertEqual(whatsapp.list_chats()[0].last_message, "group two")

    def test_works_without_session_database(self):
        (self.dir / "whatsapp.db").unlink()
        self.assertEqual([c.name for c in whatsapp.search_contacts("pat")], ["Pat"])

    def start_bridge(self, outbox):
        seen = []

        class Handler(BaseHTTPRequestHandler):
            def reply(self, body):
                seen.append((self.path, self.headers.get("Authorization")))
                self.send_response(200)
                self.end_headers()
                self.wfile.write(json.dumps(body).encode())

            def do_GET(self):
                self.reply({"path": str(outbox)})

            def do_POST(self):
                body = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
                path = body.get("media_path")
                seen.append(("media", path, path is not None and os.path.exists(path)))
                self.reply({"success": True, "message": "ok"})

            def log_message(self, *args):
                pass

        server = HTTPServer(("127.0.0.1", 0), Handler)
        threading.Thread(target=server.serve_forever, daemon=True).start()
        self.addCleanup(server.server_close)
        self.addCleanup(server.shutdown)
        patch = mock.patch.object(whatsapp, "WHATSAPP_API_BASE_URL", f"http://127.0.0.1:{server.server_port}/api")
        patch.start()
        self.addCleanup(patch.stop)
        return seen

    def test_requests_carry_token(self):
        seen = self.start_bridge(self.dir)
        self.assertEqual(whatsapp.send_message("1", "hi"), (True, "ok"))
        self.assertIn(("/api/send", "Bearer secret"), seen)
        (self.dir / "api_token").unlink()
        ok, message = whatsapp.send_message("1", "hi")
        self.assertFalse(ok)
        self.assertIn("bridge", message)

    @unittest.skipUnless(shutil.which("ffmpeg"), "needs ffmpeg")
    def test_audio_stays_in_outbox(self):
        outbox = self.dir / "outbox"
        outbox.mkdir()
        seen = self.start_bridge(outbox)
        for folder in (self.dir, outbox):
            whatsapp.audio.subprocess.run(["ffmpeg", "-v", "error", "-f", "lavfi", "-i", "sine=duration=1",
                                           str(folder / "a.wav")], check=True)
        ok, message = whatsapp.send_audio_message("1", str(self.dir / "a.wav"))
        self.assertFalse(ok)
        self.assertIn("can only be sent from", message)
        self.assertEqual(whatsapp.send_audio_message("1", str(outbox / "a.wav")), (True, "ok"))
        sent = next(s for s in seen if s[0] == "media")
        self.assertEqual(os.path.dirname(sent[1]), os.path.realpath(outbox))
        self.assertTrue(sent[2])
        self.assertEqual(os.listdir(outbox), ["a.wav"])


if __name__ == "__main__":
    unittest.main()
