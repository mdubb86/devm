"""Pool-IP lookup — softnet-era replacement for `tart ip`.

Post-B3, the Mac reaches a project's services (direct or proxied) via
the project's allocated pool IP (127.42.0.N), not the VM's own IP on
vmnet. This reads that address out of the operator's address book
rather than shelling out to `tart ip`.
"""
from pathlib import Path
import json

from . import slot


def state_file_path(project_id: str) -> Path:
    """The daemon's persisted state snapshot for one e2e project."""
    return slot.RUNTIME_DIR / "state" / f"{project_id}.json"


def book_address(project_id: str) -> str | None:
    """The pool address the operator's address book holds for the
    project, or None when it holds none."""
    if not slot.ADDRESS_BOOK.exists():
        return None
    return json.loads(slot.ADDRESS_BOOK.read_text()).get(project_id)


def pool_ip(project_id: str) -> str:
    """Return the project's allocated pool IP (127.42.0.N) from the
    operator's address book. Post-B3, this is the single canonical
    address the Mac uses to reach ANY of the project's services —
    both direct-mode (via softnet ingress) and non-direct (via daemon
    proxy). Replaces pre-B3's `tart ip <vm>` for tests written before
    softnet took over the VM's network path from vmnet."""
    ip = book_address(project_id)
    if ip is None:
        raise RuntimeError(f"the address book {slot.ADDRESS_BOOK} holds no address for {project_id} — is the VM up?")
    return ip
