import logging
import sys
from cairn_logs import Client, CairnHandler

with Client("sdk-python") as client:
    client.log("python direct", trace_id="sdk-check", attributes={"test": True})
    log = logging.getLogger("example")
    handler = CairnHandler(client)
    log.addHandler(handler)
    log.warning("python %s", "logging", extra={"trace_id": "sdk-check", "attributes": {"test": True}})
    if "--test-exceptions" in sys.argv[1:]:
        for label, text, fields in (
            ("normal", "invalid batch size", {}),
            ("custom", "original cause", {"exception.message": "approved summary", "exception.type": "Reported"}),
            ("masked", "no account for operator@example.invalid", {}),
            ("large", "x" * (250 * 1024), {}),
        ):
            try:
                raise ValueError(text)
            except ValueError:
                log.exception(label, extra={"trace_id": "sdk-errors", "attributes": fields})
    log.removeHandler(handler)
