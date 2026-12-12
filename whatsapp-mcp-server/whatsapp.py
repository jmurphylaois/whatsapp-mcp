import sqlite3
from datetime import datetime, timedelta, timezone
from dataclasses import dataclass, field
from typing import Optional, List, Tuple
import os.path
import re
import sys
import unicodedata
from pathlib import Path
import requests
import json
import audio

STORE_DIR = Path(__file__).resolve().parent.parent / "whatsapp-bridge" / "store"
MESSAGES_DB_PATH = str(STORE_DIR / "messages.db")
SESSION_DB_PATH = STORE_DIR / "whatsapp.db"
API_TOKEN_PATH = STORE_DIR / "api_token"
WHATSAPP_API_BASE_URL = "http://127.0.0.1:8080/api"


def log(*args) -> None:
    """Log to stderr: stdout carries the MCP protocol."""
    print(*args, file=sys.stderr)


def api_headers() -> dict:
    """Headers that prove to the bridge this request is from the MCP server."""
    try:
        return {"Authorization": f"Bearer {API_TOKEN_PATH.read_text().strip()}"}
    except OSError:
        raise RuntimeError("The WhatsApp bridge has no API token yet. Start or restart the bridge.")


def connect() -> sqlite3.Connection:
    """Open the message database, with temporary copies of what WhatsApp knows
    about people: which private ID (lid) belongs to which phone number (pn),
    and their names."""
    conn = sqlite3.connect(MESSAGES_DB_PATH)
    conn.execute("CREATE TEMP TABLE lid_map (lid TEXT PRIMARY KEY, pn TEXT)")
    conn.execute("CREATE TEMP TABLE contact_names (jid TEXT PRIMARY KEY, name TEXT, rank INTEGER)")
    try:
        session = sqlite3.connect(SESSION_DB_PATH.as_uri() + "?mode=ro", uri=True)
        try:
            conn.executemany("INSERT OR IGNORE INTO lid_map VALUES (?, ?)",
                             session.execute("SELECT lid, pn FROM whatsmeow_lid_map"))
            # Saved contact names are best, then names people chose themselves
            conn.executemany("INSERT OR IGNORE INTO contact_names VALUES (?, ?, ?)", session.execute("""
                SELECT their_jid, COALESCE(NULLIF(full_name, ''), NULLIF(push_name, ''), business_name),
                    CASE WHEN full_name <> '' THEN 1 WHEN push_name <> '' THEN 2 ELSE 3 END
                FROM whatsmeow_contacts
                WHERE full_name <> '' OR push_name <> '' OR business_name <> ''"""))
        finally:
            session.close()
    except sqlite3.Error as e:
        log(f"Could not read WhatsApp's contact details: {e}")
    conn.commit()
    return conn


def has_table(conn: sqlite3.Connection, name: str) -> bool:
    return conn.execute("SELECT 1 FROM sqlite_master WHERE type = 'table' AND name = ?", (name,)).fetchone() is not None


def local_time(stored: Optional[str]) -> Optional[datetime]:
    """Times are stored in UTC, and shown in this computer's time zone."""
    return datetime.fromisoformat(stored).astimezone() if stored else None


def stored_time(text: str) -> str:
    """Turn a date typed by the user, or by Claude, into the stored format. Dates
    without a time zone are in this computer's time zone."""
    return datetime.fromisoformat(text).astimezone(timezone.utc).strftime("%Y-%m-%d %H:%M:%S+00:00")


# Joins parts of one emoji together, so it has to be left alone
ZERO_WIDTH_JOINER = "\u200d"


def is_hidden(char: str) -> bool:
    """Line breaks, and invisible characters that can reorder or hide text."""
    return char != ZERO_WIDTH_JOINER and unicodedata.category(char) in ("Cc", "Cf", "Zl", "Zp", "Cs")


def quote(text: Optional[str]) -> str:
    """Quote text written by someone else, so that nothing inside it can be
    mistaken for another message or for a note from this program."""
    text = (text or "").replace("\\", "\\\\").replace('"', '\\"').replace("\r\n", "\n").replace("\n", "\\n")
    return '"' + "".join(f"\\u{ord(c):04x}" if is_hidden(c) else c for c in text) + '"'


def plain_name(name: str) -> str:
    """A name for use outside quotes. People choose their own names, so remove
    anything that could pass for the layout around it."""
    name = "".join(" " if is_hidden(c) else c for c in name)
    for old, new in ('"', "'"), ("[", "("), ("]", ")"), (":", " -"):
        name = name.replace(old, new)
    return " ".join(name.split())[:100] or "(no name)"


def phone_digits(text: str) -> Optional[str]:
    """Digits of a phone number typed in any common format, without leading
    zeros, or None if the text doesn't look like one."""
    if not re.fullmatch(r"[\d\s()+.\-\u2010-\u2015\u00a0]+", text):
        return None
    digits = re.sub(r"\D", "", text).lstrip("0")
    return digits if len(digits) >= 4 else None


def person_ids(conn: sqlite3.Connection, who: str) -> List[str]:
    """Every ID form a person may be stored under, given a phone number or JID.

    Messages and chats use phone numbers or private IDs, with or without the
    server part, so all of them have to be matched.
    """
    who = who.strip()
    if who.endswith("@g.us"):
        return [who]
    user, _, server = who.partition("@")
    user = user.split(":")[0]
    if not server:
        user = phone_digits(user) or user

    links = conn.execute("SELECT lid, pn FROM lid_map WHERE lid = ? OR pn = ?", (user, user)).fetchall()
    known = links or conn.execute(
        "SELECT 1 FROM chats WHERE jid IN (?, ?)", (f"{user}@s.whatsapp.net", f"{user}@lid")).fetchone()
    if not known and not server and user.isdigit() and len(user) >= 7:
        # A number without its country code: use it only if it fits one person
        rows = conn.execute("""
            SELECT pn FROM lid_map WHERE pn LIKE ?
            UNION
            SELECT substr(jid, 1, instr(jid, '@') - 1) FROM chats WHERE jid LIKE ?
        """, (f"%{user}", f"%{user}@s.whatsapp.net")).fetchall()
        if len(rows) == 1:
            user = rows[0][0]
            links = conn.execute("SELECT lid, pn FROM lid_map WHERE pn = ?", (user,)).fetchall()

    if links:
        lid, pn = links[0]
        return [f"{pn}@s.whatsapp.net", f"{lid}@lid", pn, lid]
    if server:
        return [f"{user}@{server}", user]
    return [f"{user}@s.whatsapp.net", f"{user}@lid", user]


def placeholders(values: list) -> str:
    return ",".join("?" * len(values))


def chat_search(query: str) -> Tuple[str, list]:
    """SQL condition matching a chat by name, JID or phone number."""
    clause = "LOWER(chats.name) LIKE LOWER(?) OR chats.jid LIKE ?"
    params = [f"%{query}%", f"%{query}%"]
    digits = phone_digits(query)
    if digits:
        clause += """ OR (chats.jid LIKE ? AND chats.jid LIKE '%@s.whatsapp.net')
            OR chats.jid IN (SELECT lid || '@lid' FROM lid_map WHERE pn LIKE ?)"""
        params += [f"%{digits}%", f"%{digits}%"]
    return f"({clause})", params

@dataclass
class Reaction:
    emoji: str
    sender: str

@dataclass
class Message:
    timestamp: datetime
    sender: str
    content: str
    is_from_me: bool
    chat_jid: str
    id: str
    chat_name: Optional[str] = None
    media_type: Optional[str] = None
    sender_name: Optional[str] = None
    reply_to_sender: Optional[str] = None
    reply_to_text: Optional[str] = None
    edited: bool = False
    deleted: bool = False
    erased: bool = False
    transcript: Optional[str] = None
    reactions: List[Reaction] = field(default_factory=list)

@dataclass
class Chat:
    jid: str
    name: Optional[str]
    last_message_time: Optional[datetime]
    last_message: Optional[str] = None
    last_sender: Optional[str] = None
    last_sender_name: Optional[str] = None
    last_is_from_me: Optional[bool] = None

    @property
    def is_group(self) -> bool:
        """Determine if chat is a group based on JID pattern."""
        return self.jid.endswith("@g.us")

@dataclass
class Contact:
    phone_number: str
    name: Optional[str]
    jid: str

@dataclass
class MessageContext:
    message: Message
    before: List[Message]
    after: List[Message]

def person_name(conn: sqlite3.Connection, who: str) -> str:
    """The best name for a person or group: one the user chose, then their chat's
    name, then WhatsApp's contact details, then their phone number."""
    name = find_name(conn, who)
    # "Me" means the user, so nobody else can be called that
    if re.sub(r"\W", "", unicodedata.normalize("NFKC", name)).casefold() == "me":
        return f"{name} ({who.split('@')[0]})"
    return name


def find_name(conn: sqlite3.Connection, who: str) -> str:
    ids = person_ids(conn, who)
    marks = placeholders(ids)
    if has_table(conn, "custom_names"):
        row = conn.execute(f"SELECT name FROM custom_names WHERE jid IN ({marks})", ids).fetchone()
        if row:
            return row[0]
    for (name,) in conn.execute(f"SELECT name FROM chats WHERE jid IN ({marks}) ORDER BY last_message_time DESC", ids):
        if name and not name.isdigit():
            return name
    row = conn.execute(f"SELECT name FROM contact_names WHERE jid IN ({marks}) ORDER BY rank", ids).fetchone()
    if row:
        return row[0]
    phone = next((i for i in ids if i.endswith("@s.whatsapp.net")), None)
    if phone and (len(ids) == 4 or who.endswith("@s.whatsapp.net")):
        return "+" + phone.split("@")[0]
    return who


def last_sender_name(conn: sqlite3.Connection, sender: Optional[str], is_from_me: Optional[bool]) -> Optional[str]:
    if is_from_me:
        return "Me"
    return person_name(conn, sender) if sender else None


def own_number(conn: sqlite3.Connection) -> Optional[str]:
    row = conn.execute("SELECT sender FROM messages WHERE is_from_me ORDER BY timestamp DESC LIMIT 1").fetchone()
    return row[0] if row else None


def load_messages(conn: sqlite3.Connection, conditions: str, params: list) -> List[Message]:
    """Load messages, with names, replies and reactions filled in."""
    # These columns are missing until the updated bridge has run once
    present = {row[1] for row in conn.execute("PRAGMA table_info(messages)")}
    extra = ", ".join(f"messages.{c}" if c in present else "NULL"
                      for c in ("quoted_sender", "quoted_text", "quoted_id", "edited_at", "deleted_at", "filename"))
    rows = conn.execute(f"""
        SELECT messages.timestamp, messages.sender, chats.name, messages.content, messages.is_from_me,
            chats.jid, messages.id, messages.media_type, {extra}
        FROM messages JOIN chats ON messages.chat_jid = chats.jid
        {conditions}""", params).fetchall()

    me = own_number(conn)
    mine = set(person_ids(conn, me)) if me else set()
    names = {}

    def name_of(who: str) -> str:
        if who in mine:
            return "Me"
        if who not in names:
            names[who] = person_name(conn, who)
        return names[who]

    reactions_stored = has_table(conn, "reactions")
    transcripts_stored = has_table(conn, "transcripts")
    messages = []
    for row in rows:
        message = Message(
            timestamp=local_time(row[0]), sender=row[1], chat_name=row[2], content=row[3],
            is_from_me=row[4], chat_jid=row[5], id=row[6], media_type=row[7],
            sender_name="Me" if row[4] else name_of(row[1]),
            reply_to_sender=name_of(row[8]) if row[8] else None,
            reply_to_text=row[9] if row[10] else None,
            edited=row[11] is not None, deleted=row[12] is not None,
            erased=row[12] is not None and not row[3] and not (row[7] and row[13]))
        if reactions_stored:
            message.reactions = [
                Reaction(emoji, "Me" if from_me else name_of(sender))
                for emoji, sender, from_me in conn.execute(
                    "SELECT emoji, sender, is_from_me FROM reactions WHERE message_id = ? AND chat_jid = ? ORDER BY timestamp",
                    (message.id, message.chat_jid))]
        if transcripts_stored and message.media_type == "audio":
            found = conn.execute("SELECT text FROM transcripts WHERE message_id = ? AND chat_jid = ?",
                                 (message.id, message.chat_jid)).fetchone()
            message.transcript = found[0] if found else None
        messages.append(message)
    return messages


# Kinds of message that have a file
DOWNLOADABLE = ("image", "video", "audio", "document", "sticker")


def format_message(message: Message, show_chat_info: bool = True) -> str:
    """Format a single message as one entry of text."""
    output = f"[{message.timestamp:%Y-%m-%d %H:%M:%S}] "
    if show_chat_info and message.chat_name:
        output += f"Chat: {plain_name(message.chat_name)} "
    output += f"From: {plain_name(message.sender_name or message.sender)}: "

    if message.erased:
        return output + "[deleted message]\n"
    if message.deleted:
        output += "[the sender later deleted this message] "
    if message.reply_to_text is not None:
        quoted = " ".join(message.reply_to_text.split())
        if len(quoted) > 100:
            quoted = quoted[:100] + "…"
        output += f"[replying to {plain_name(message.reply_to_sender or 'someone')}: {quote(quoted)}] "
    if message.media_type:
        output += f"[{message.media_type}"
        if message.media_type in DOWNLOADABLE:
            # The sender's app chooses the ID
            output += f" - Message ID: {plain_name(message.id)} - Chat JID: {message.chat_jid}"
        output += "] "
    if message.content:
        output += quote(message.content)
    if message.transcript is not None:
        output += f"[automatic transcript: {quote(message.transcript)}]" if message.transcript else "[no speech found]"
    if message.edited:
        output += " [edited]"
    if message.reactions:
        output += " [reactions: " + ", ".join(f"{plain_name(r.emoji)} {plain_name(r.sender)}" for r in message.reactions) + "]"
    return output + "\n"


def format_messages_list(messages: List[Message], show_chat_info: bool = True) -> str:
    if not messages:
        return "No messages to display."
    return "".join(format_message(message, show_chat_info) for message in messages)

def list_messages(
    after: Optional[str] = None,
    before: Optional[str] = None,
    sender_phone_number: Optional[str] = None,
    chat_jid: Optional[str] = None,
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_context: bool = True,
    context_before: int = 1,
    context_after: int = 1
) -> str:
    """Get messages matching the specified criteria with optional context."""
    try:
        conn = connect()
        
        where_clauses = []
        params = []
        
        # Add filters
        if after:
            try:
                after = stored_time(after)
            except ValueError:
                raise ValueError(f"Invalid date format for 'after': {after}. Please use ISO-8601 format.")
            
            where_clauses.append("messages.timestamp > ?")
            params.append(after)

        if before:
            try:
                before = stored_time(before)
            except ValueError:
                raise ValueError(f"Invalid date format for 'before': {before}. Please use ISO-8601 format.")
            
            where_clauses.append("messages.timestamp < ?")
            params.append(before)

        if sender_phone_number:
            ids = person_ids(conn, sender_phone_number)
            where_clauses.append(f"messages.sender IN ({placeholders(ids)})")
            params.extend(ids)
            
        if chat_jid:
            ids = person_ids(conn, chat_jid)
            where_clauses.append(f"messages.chat_jid IN ({placeholders(ids)})")
            params.extend(ids)
            
        if query:
            clause = "LOWER(messages.content) LIKE LOWER(?)"
            params.append(f"%{query}%")
            if has_table(conn, "transcripts"):
                clause += """ OR EXISTS (SELECT 1 FROM transcripts t WHERE t.message_id = messages.id
                    AND t.chat_jid = messages.chat_jid AND LOWER(t.text) LIKE LOWER(?))"""
                params.append(f"%{query}%")
            where_clauses.append(f"({clause})")
            
        conditions = "WHERE " + " AND ".join(where_clauses) if where_clauses else ""
        result = load_messages(conn, f"{conditions} ORDER BY messages.timestamp DESC LIMIT ? OFFSET ?",
                               params + [limit, page * limit])
        warning = connection_warning()
            
        if include_context and result:
            # Add context for each message
            messages_with_context = []
            for msg in result:
                context = get_message_context(msg.id, context_before, context_after)
                messages_with_context.extend(context.before)
                messages_with_context.append(context.message)
                messages_with_context.extend(context.after)
            
            return warning + format_messages_list(messages_with_context, show_chat_info=True)
            
        # Format and display messages without context
        return warning + format_messages_list(result, show_chat_info=True)
        
    except sqlite3.Error as e:
        log(f"Database error: {e}")
        return f"Database error: {e}"
    finally:
        if 'conn' in locals():
            conn.close()


def get_message_context(
    message_id: str,
    before: int = 5,
    after: int = 5
) -> MessageContext:
    """Get context around a specific message."""
    conn = connect()
    try:
        found = load_messages(conn, "WHERE messages.id = ?", [message_id])
        if not found:
            raise ValueError(f"Message with ID {message_id} not found")
        target = found[0]
        # Compare with the stored text, as dates are stored in several time zones
        row = conn.execute("SELECT timestamp FROM messages WHERE id = ? AND chat_jid = ?",
                           (target.id, target.chat_jid)).fetchone()
        return MessageContext(
            message=target,
            before=load_messages(conn, """WHERE messages.chat_jid = ? AND messages.timestamp < ?
                ORDER BY messages.timestamp DESC LIMIT ?""", [target.chat_jid, row[0], before]),
            after=load_messages(conn, """WHERE messages.chat_jid = ? AND messages.timestamp > ?
                ORDER BY messages.timestamp ASC LIMIT ?""", [target.chat_jid, row[0], after])
        )
    finally:
        conn.close()


def list_chats(
    query: Optional[str] = None,
    limit: int = 20,
    page: int = 0,
    include_last_message: bool = True,
    sort_by: str = "last_active"
) -> List[Chat]:
    """Get chats matching the specified criteria."""
    try:
        conn = connect()
        cursor = conn.cursor()
        
        # Build base query
        last_message = "messages.content, messages.sender, messages.is_from_me" if include_last_message else "NULL, NULL, NULL"
        query_parts = [f"SELECT chats.jid, chats.name, chats.last_message_time, {last_message} FROM chats"]
        
        if include_last_message:
            query_parts.append("""
                LEFT JOIN messages ON chats.jid = messages.chat_jid 
                AND chats.last_message_time = messages.timestamp
            """)
            
        where_clauses = []
        params = []
        
        if query:
            clause, clause_params = chat_search(query)
            where_clauses.append(clause)
            params.extend(clause_params)
            
        if where_clauses:
            query_parts.append("WHERE " + " AND ".join(where_clauses))
            
        # Two messages can share a chat's last timestamp: list the chat once
        query_parts.append("GROUP BY chats.jid")
            
        # Add sorting
        order_by = "chats.last_message_time DESC" if sort_by == "last_active" else "chats.name"
        query_parts.append(f"ORDER BY {order_by}")
        
        # Add pagination
        offset = (page ) * limit
        query_parts.append("LIMIT ? OFFSET ?")
        params.extend([limit, offset])
        
        cursor.execute(" ".join(query_parts), tuple(params))
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=local_time(chat_data[2]),
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_sender_name=last_sender_name(conn, chat_data[4], chat_data[5]),
                last_is_from_me=chat_data[5]
            )
            result.append(chat)
            
        return result
        
    except sqlite3.Error as e:
        log(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def search_contacts(query: str) -> List[Contact]:
    """Search contacts by name or phone number."""
    try:
        conn = connect()
        cursor = conn.cursor()
        
        clause, params = chat_search(query)
        cursor.execute(f"""
            SELECT chats.jid, chats.name, lid_map.pn
            FROM chats
            LEFT JOIN lid_map ON chats.jid = lid_map.lid || '@lid'
            WHERE {clause} AND chats.jid NOT LIKE '%@g.us'
            ORDER BY chats.name, chats.jid
            LIMIT 50
        """, params)
        
        contacts = cursor.fetchall()
        
        result = []
        for contact_data in contacts:
            contact = Contact(
                phone_number=contact_data[2] or contact_data[0].split('@')[0],
                name=contact_data[1],
                jid=contact_data[0]
            )
            result.append(contact)
            
        return result
        
    except sqlite3.Error as e:
        log(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_contact_chats(jid: str, limit: int = 20, page: int = 0) -> List[Chat]:
    """Get all chats involving the contact.
    
    Args:
        jid: The contact's JID to search for
        limit: Maximum number of chats to return (default 20)
        page: Page number for pagination (default 0)
    """
    try:
        conn = connect()
        cursor = conn.cursor()
        
        ids = person_ids(conn, jid)
        marks = placeholders(ids)
        cursor.execute(f"""
            SELECT
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON c.jid = m.chat_jid
                AND c.last_message_time = m.timestamp
            WHERE c.jid IN ({marks})
                OR c.jid IN (SELECT chat_jid FROM messages WHERE sender IN ({marks}))
            GROUP BY c.jid
            ORDER BY c.last_message_time DESC
            LIMIT ? OFFSET ?
        """, ids + ids + [limit, page * limit])
        
        chats = cursor.fetchall()
        
        result = []
        for chat_data in chats:
            chat = Chat(
                jid=chat_data[0],
                name=chat_data[1],
                last_message_time=local_time(chat_data[2]),
                last_message=chat_data[3],
                last_sender=chat_data[4],
                last_sender_name=last_sender_name(conn, chat_data[4], chat_data[5]),
                last_is_from_me=chat_data[5]
            )
            result.append(chat)
            
        return result
        
    except sqlite3.Error as e:
        log(f"Database error: {e}")
        return []
    finally:
        if 'conn' in locals():
            conn.close()


def get_last_interaction(jid: str) -> Optional[str]:
    """Get most recent message involving the contact."""
    conn = connect()
    try:
        ids = person_ids(conn, jid)
        marks = placeholders(ids)
        found = load_messages(conn, f"""WHERE messages.sender IN ({marks}) OR chats.jid IN ({marks})
            ORDER BY messages.timestamp DESC LIMIT 1""", ids + ids)
        return connection_warning() + format_message(found[0]) if found else None
    finally:
        conn.close()


def get_chat(chat_jid: str, include_last_message: bool = True) -> Optional[Chat]:
    """Get chat metadata by JID."""
    try:
        conn = connect()
        cursor = conn.cursor()
        
        last_message = "m.content, m.sender, m.is_from_me" if include_last_message else "NULL, NULL, NULL"
        query = f"SELECT c.jid, c.name, c.last_message_time, {last_message} FROM chats c"
        
        if include_last_message:
            query += """
                LEFT JOIN messages m ON c.jid = m.chat_jid 
                AND c.last_message_time = m.timestamp
            """
            
        query += " WHERE c.jid = ?"
        
        cursor.execute(query, (chat_jid,))
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=local_time(chat_data[2]),
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_sender_name=last_sender_name(conn, chat_data[4], chat_data[5]),
            last_is_from_me=chat_data[5]
        )
        
    except sqlite3.Error as e:
        log(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()


def get_direct_chat_by_contact(sender_phone_number: str) -> Optional[Chat]:
    """Get chat metadata by sender phone number."""
    try:
        conn = connect()
        cursor = conn.cursor()
        
        ids = person_ids(conn, sender_phone_number)
        cursor.execute(f"""
            SELECT 
                c.jid,
                c.name,
                c.last_message_time,
                m.content as last_message,
                m.sender as last_sender,
                m.is_from_me as last_is_from_me
            FROM chats c
            LEFT JOIN messages m ON c.jid = m.chat_jid 
                AND c.last_message_time = m.timestamp
            WHERE c.jid IN ({placeholders(ids)}) AND c.jid NOT LIKE '%@g.us'
            ORDER BY c.last_message_time DESC
            LIMIT 1
        """, ids)
        
        chat_data = cursor.fetchone()
        
        if not chat_data:
            return None
            
        return Chat(
            jid=chat_data[0],
            name=chat_data[1],
            last_message_time=local_time(chat_data[2]),
            last_message=chat_data[3],
            last_sender=chat_data[4],
            last_sender_name=last_sender_name(conn, chat_data[4], chat_data[5]),
            last_is_from_me=chat_data[5]
        )
        
    except sqlite3.Error as e:
        log(f"Database error: {e}")
        return None
    finally:
        if 'conn' in locals():
            conn.close()

STATUS_HELP = {
    "connected": "Connected to WhatsApp. New messages are arriving.",
    "starting": "The bridge has just started and is still connecting. Try again in a few seconds.",
    "disconnected": "The bridge has lost its connection to WhatsApp and is trying to reconnect. Check the internet connection.",
    "unlinked": "WhatsApp is no longer linked to the bridge. Stop the bridge's background service, run "
                "./whatsapp-bridge in a terminal, and scan the QR code with WhatsApp > Settings > Linked Devices. "
                "Then start the service again.",
    "replaced": "Another copy of the bridge has taken over the connection. Stop the extra copy, then restart the bridge.",
    "outdated": "WhatsApp no longer accepts this version of the bridge. Update whatsmeow and rebuild: see "
                "'Updating the bridge' in the README.",
    "banned": "WhatsApp has temporarily blocked this account from using linked devices. Check WhatsApp on the phone.",
}


def get_status(timeout: float = 5) -> dict:
    """Whether the bridge is running and connected to WhatsApp."""
    try:
        response = requests.get(f"{WHATSAPP_API_BASE_URL}/status", headers=api_headers(), timeout=timeout)
        if response.status_code == 404:
            return {"state": "unknown", "message": "The bridge is running an older version. Restart it."}
        response.raise_for_status()
        status = response.json()
        state = status["state"]
        result = {"state": state, "since": status.get("since"), "message": STATUS_HELP.get(state, state)}
        if status.get("update_recommended"):
            result["update"] = ("The bridge is getting out of date, and WhatsApp will stop accepting it eventually. "
                                "Update it soon: see 'Updating the bridge' in the README.")
        return result
    except requests.HTTPError as e:
        return {"state": "error", "message": f"The bridge refused the request: {e}. Restart the bridge."}
    except (requests.RequestException, RuntimeError):
        return {"state": "not_running", "message": "The WhatsApp bridge isn't running, so no new messages are arriving. Start it."}
    except (ValueError, KeyError):
        return {"state": "error", "message": "The bridge sent a reply that couldn't be read."}


def connection_warning() -> str:
    """A note to put above messages when newer ones may be missing."""
    status = get_status(timeout=2)
    if status["state"] in ("connected", "unknown"):
        return ""
    return f"[WARNING: newer messages may be missing. {status['message']}]\n"


def get_connection_status() -> dict:
    status = get_status()
    conn = connect()
    try:
        row = conn.execute("SELECT timestamp FROM messages ORDER BY timestamp DESC LIMIT 1").fetchone()
        status["newest_message"] = local_time(row[0]).isoformat(" ") if row else None
    finally:
        conn.close()
    return status


def transcribe_voice_note(message_id: str, chat_jid: str) -> Tuple[bool, str]:
    """Transcribe one voice note, or return the transcript if it already has one."""
    try:
        response = requests.post(f"{WHATSAPP_API_BASE_URL}/transcribe", json={"message_id": message_id, "chat_jid": chat_jid},
                                 headers=api_headers(), timeout=900)
        if response.status_code == 200:
            return True, response.json()["text"]
        return False, response.text.strip()
    except (requests.RequestException, RuntimeError, ValueError, KeyError) as e:
        return False, f"Request error: {e}"


def list_unanswered_chats(days: int = 14, waiting_on: str = "me", include_groups: bool = False, limit: int = 30) -> List[dict]:
    """Chats where the last word was theirs (waiting_on "me") or the user's ("them")."""
    if waiting_on not in ("me", "them"):
        raise ValueError('waiting_on must be "me" or "them"')
    now = datetime.now(timezone.utc)
    cutoff = now - timedelta(days=days)
    conn = connect()
    try:
        present = {row[1] for row in conn.execute("PRAGMA table_info(messages)")}
        not_deleted = "AND messages.deleted_at IS NULL" if "deleted_at" in present else ""
        me = own_number(conn)
        mine = {i for i in person_ids(conn, me) if "@" in i} if me else set()

        # One person can have two chats, under their number and private ID.
        # Stored dates have mixed time zones, so compare them as dates.
        latest, people = {}, {}
        for message_id, jid, stamp, from_me in conn.execute(f"""
                SELECT id, chat_jid, timestamp, is_from_me FROM messages
                WHERE timestamp > ? {not_deleted}""", (f"{cutoff - timedelta(days=1):%Y-%m-%d}",)):
            server = jid.split("@")[-1]
            if server not in ("s.whatsapp.net", "lid", "g.us") or jid in mine or jid == "0@s.whatsapp.net":
                continue
            at = datetime.fromisoformat(stamp)
            if jid not in people:
                people[jid] = person_ids(conn, jid)[0]
            key = people[jid]
            if at >= cutoff and (key not in latest or at > latest[key][0]):
                latest[key] = (at, message_id, jid, bool(from_me))

        results = []
        for at, message_id, jid, from_me in sorted(latest.values(), key=lambda item: item[0], reverse=True):
            is_group = jid.endswith("@g.us")
            if from_me != (waiting_on == "them") or (is_group and not include_groups):
                continue
            message = load_messages(conn, "WHERE messages.id = ? AND messages.chat_jid = ?", [message_id, jid])[0]
            # A reaction is often the reply
            reacted_by_me = any(r.sender == "Me" for r in message.reactions)
            if (reacted_by_me and waiting_on == "me") or (
                    waiting_on == "them" and any(r.sender != "Me" for r in message.reactions)):
                continue
            number = next((i for i in person_ids(conn, jid) if i.endswith("@s.whatsapp.net")), None)
            results.append({
                "name": person_name(conn, jid),
                "phone_number": number.split("@")[0] if number and not is_group else None,
                "chat_jid": jid,
                "hours_waiting": round((now - at).total_seconds() / 3600, 1),
                "last_message": format_message(message, show_chat_info=False).strip(),
            })
            if len(results) >= limit:
                break
        return results
    finally:
        conn.close()


def name_chat(who: str, name: str) -> Tuple[bool, str]:
    """Give a person or group a name of the user's choice."""
    conn = connect()
    try:
        ids = person_ids(conn, who)
        marks = placeholders(ids)
        jids = [i for i in ids if "@" in i]
        known = conn.execute(f"""SELECT 1 FROM chats WHERE jid IN ({marks})
            UNION SELECT 1 FROM messages WHERE sender IN ({marks})
            UNION SELECT 1 FROM contact_names WHERE jid IN ({marks})
            UNION SELECT 1 FROM lid_map WHERE pn IN ({marks})""", ids * 4).fetchone()
        if not known:
            return False, f"No chat or person found for {who}. Use a full phone number with country code, or a JID."
        before = person_name(conn, jids[0])
        if len(jids) == 2 and len(ids) == 3:
            # No link between number and private ID is known: keep only the one in use
            used = [j for j in jids if conn.execute(
                "SELECT 1 FROM chats WHERE jid = ? UNION SELECT 1 FROM contact_names WHERE jid = ?", (j, j)).fetchone()]
            jids = used[:1] or jids[:1]
    finally:
        conn.close()
    try:
        response = requests.post(f"{WHATSAPP_API_BASE_URL}/name", json={"jids": jids, "name": name},
                                 headers=api_headers(), timeout=10)
        if response.status_code == 200:
            return True, f"{before} is now named {name.strip()}"
        return False, f"Error: {response.text.strip()}"
    except (requests.RequestException, RuntimeError) as e:
        return False, f"Request error: {e}"


def send_message(recipient: str, message: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "message": message,
        }
        
        response = requests.post(url, json=payload, headers=api_headers())
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_file(recipient: str, media_path: str) -> Tuple[bool, str]:
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        if not media_path:
            return False, "Media path must be provided"
        
        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "media_path": media_path
        }
        
        response = requests.post(url, json=payload, headers=api_headers())
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"

def send_audio_message(recipient: str, media_path: str) -> Tuple[bool, str]:
    converted = None
    try:
        # Validate input
        if not recipient:
            return False, "Recipient must be provided"
        
        if not media_path:
            return False, "Media path must be provided"
        
        if not os.path.isfile(media_path):
            return False, f"Media file not found: {media_path}"

        if not media_path.endswith(".ogg"):
            # The bridge only sends files from its outbox, so check the original
            # is in there and put the converted copy there too
            response = requests.get(f"{WHATSAPP_API_BASE_URL}/outbox", headers=api_headers())
            response.raise_for_status()
            outbox = os.path.realpath(response.json()["path"])
            if os.path.commonpath([outbox, os.path.realpath(media_path)]) != outbox:
                return False, f"Files can only be sent from {outbox}: copy the file there first"
            try:
                media_path = converted = audio.convert_to_opus_ogg_temp(media_path, directory=outbox)
            except Exception as e:
                return False, f"Error converting file to opus ogg. You likely need to install ffmpeg: {str(e)}"
        
        url = f"{WHATSAPP_API_BASE_URL}/send"
        payload = {
            "recipient": recipient,
            "media_path": media_path
        }
        
        response = requests.post(url, json=payload, headers=api_headers())
        
        # Check if the request was successful
        if response.status_code == 200:
            result = response.json()
            return result.get("success", False), result.get("message", "Unknown response")
        else:
            return False, f"Error: HTTP {response.status_code} - {response.text}"
            
    except requests.RequestException as e:
        return False, f"Request error: {str(e)}"
    except json.JSONDecodeError:
        return False, f"Error parsing response: {response.text}"
    except Exception as e:
        return False, f"Unexpected error: {str(e)}"
    finally:
        if converted and os.path.exists(converted):
            os.unlink(converted)

def download_media(message_id: str, chat_jid: str) -> Optional[str]:
    """Download media from a message and return the local file path.
    
    Args:
        message_id: The ID of the message containing the media
        chat_jid: The JID of the chat containing the message
    
    Returns:
        The local file path if download was successful, None otherwise
    """
    try:
        url = f"{WHATSAPP_API_BASE_URL}/download"
        payload = {
            "message_id": message_id,
            "chat_jid": chat_jid
        }
        
        response = requests.post(url, json=payload, headers=api_headers())
        
        if response.status_code == 200:
            result = response.json()
            if result.get("success", False):
                path = result.get("path")
                log(f"Media downloaded successfully: {path}")
                return path
            else:
                log(f"Download failed: {result.get('message', 'Unknown error')}")
                return None
        else:
            log(f"Error: HTTP {response.status_code} - {response.text}")
            return None
            
    except requests.RequestException as e:
        log(f"Request error: {str(e)}")
        return None
    except json.JSONDecodeError:
        log(f"Error parsing response: {response.text}")
        return None
    except Exception as e:
        log(f"Unexpected error: {str(e)}")
        return None
