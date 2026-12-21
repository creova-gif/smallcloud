from __future__ import annotations

import os
import sqlite3
from collections.abc import AsyncIterator
from contextlib import asynccontextmanager

from fastapi import FastAPI, HTTPException
from pydantic import BaseModel, Field

DB_PATH = os.environ.get("SMALLCLOUD_SQLITE_PATH", "/data/app.db")
# Set by the daemon on edge read replicas: the DB is a litestream
# restore mounted read-only — never write, never run pragmas that
# need write access.
READ_REPLICA = os.environ.get("SC_READ_REPLICA") == "1"


def _connect() -> sqlite3.Connection:
    if READ_REPLICA:
        # immutable=1: the litestream-restored file is WAL-mode but has
        # no -shm/-wal sidecars on the read-only mount, so plain mode=ro
        # fails to open. The daemon atomically swaps the file per
        # generation and bounces this container, so no connection ever
        # spans a replacement.
        return sqlite3.connect(f"file:{DB_PATH}?mode=ro&immutable=1", uri=True)
    return sqlite3.connect(DB_PATH)


def _init_db() -> None:
    if READ_REPLICA:
        with _connect() as conn:
            conn.execute("SELECT 1;")
        return
    os.makedirs(os.path.dirname(DB_PATH) or ".", exist_ok=True)
    with _connect() as conn:
        conn.execute("PRAGMA journal_mode=WAL;")
        conn.execute("PRAGMA busy_timeout=5000;")
        conn.execute(
            """
            CREATE TABLE IF NOT EXISTS items (
                id INTEGER PRIMARY KEY AUTOINCREMENT,
                org_id TEXT NOT NULL,
                name TEXT NOT NULL
            );
            """
        )
        conn.commit()


@asynccontextmanager
async def lifespan(_app: FastAPI) -> AsyncIterator[None]:
    _init_db()
    yield


app = FastAPI(title="SmallCloud FastAPI Starter", lifespan=lifespan)


class ItemCreate(BaseModel):
    org_id: str = Field(min_length=2, max_length=63)
    name: str = Field(min_length=1, max_length=120)


class ItemOut(BaseModel):
    id: int
    org_id: str
    name: str


@app.get("/healthz")
def healthz() -> dict[str, str]:
    return {"status": "ok"}


@app.post("/items", response_model=ItemOut)
def create_item(payload: ItemCreate) -> ItemOut:
    if READ_REPLICA:
        raise HTTPException(status_code=503, detail="read replica: writes go to the primary")
    with _connect() as conn:
        cur = conn.execute(
            "INSERT INTO items (org_id, name) VALUES (?, ?)",
            (payload.org_id, payload.name),
        )
        conn.commit()
        row_id = int(cur.lastrowid or 0)
    return ItemOut(id=row_id, org_id=payload.org_id, name=payload.name)


@app.get("/items", response_model=list[ItemOut])
def list_items() -> list[ItemOut]:
    with _connect() as conn:
        rows = conn.execute("SELECT id, org_id, name FROM items ORDER BY id;").fetchall()
    return [ItemOut(id=int(r[0]), org_id=str(r[1]), name=str(r[2])) for r in rows]
