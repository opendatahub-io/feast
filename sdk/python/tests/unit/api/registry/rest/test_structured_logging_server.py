"""Request logging against the real RestRegistryServer in Data Registry mode."""

import json
import logging
import socket
import threading
import time
import urllib.request

import pytest
from fastapi.testclient import TestClient

from feast import FeatureStore
from feast.api.registry.rest import structured_logging as sl
from feast.api.registry.rest.rest_registry_server import RestRegistryServer
from feast.repo_config import RepoConfig

CANARIES = ("canary-bearer-token", "canary-query-value", "canary-body-value")


@pytest.fixture
def store(tmp_path, monkeypatch):
    monkeypatch.setenv("DATA_REGISTRY_ENABLED", "true")
    monkeypatch.setattr(
        "feast.api.registry.rest.request_metrics.start_data_registry_metrics_server",
        lambda **kwargs: None,
    )
    config = RepoConfig.model_validate(
        {
            "registry": {
                "registry_type": "sql",
                "path": f"sqlite:///{tmp_path / 'registry.db'}",
            },
            "project": "demo_project",
            "provider": "local",
            "offline_store": {"type": "file"},
            "online_store": {"type": "sqlite", "path": ":memory:"},
        }
    )
    return FeatureStore(config=config)


@pytest.fixture(autouse=True)
def restore_logger_levels():
    names = ("feast", "uvicorn", "uvicorn.error", "uvicorn.access")
    saved = {
        n: (logging.getLogger(n).level, list(logging.getLogger(n).handlers))
        for n in names
    }
    yield
    for n, (level, handlers) in saved.items():
        lg = logging.getLogger(n)
        lg.setLevel(level)
        lg.handlers[:] = handlers


def _event_lines(text: str) -> list[dict]:
    events = []
    for line in text.splitlines():
        try:
            parsed = json.loads(line)
        except ValueError:
            continue
        if isinstance(parsed, dict) and parsed.get("event") == "http_request":
            events.append(parsed)
    return events


def test_debug_level_logs_no_credentials_queries_or_bodies(
    store, monkeypatch, caplog, capsys
):
    # Regression guard, not proof of safety: Feast logs nothing on these routes
    # today, so this only fails if a future log line (ours, Feast's, uvicorn's)
    # writes a token, query-string value or request body at DEBUG.
    monkeypatch.setenv(sl.LOG_LEVEL_ENV, "DEBUG")
    app = RestRegistryServer(store).app
    # The level must really be applied, or the check below proves nothing.
    assert logging.getLogger("feast").level == logging.DEBUG
    assert logging.getLogger("uvicorn").level == logging.DEBUG
    client = TestClient(app, raise_server_exceptions=False)
    with caplog.at_level(logging.DEBUG):
        client.get(
            "/v1/demo-user/namespaces?secret=canary-query-value",
            headers={"authorization": "Bearer canary-bearer-token"},
        )
        client.post(
            "/v1/demo-user/namespaces/default/tables",
            json={"name": "canary-body-value"},
            headers={"authorization": "Bearer canary-bearer-token"},
        )
        client.get("/v1/demo-user/missing-route?secret=canary-query-value")
    # Server-side loggers only: httpx (the test client) logs the request URL itself.
    server_logs = "\n".join(
        r.getMessage()
        for r in caplog.records
        if r.name.split(".")[0] in ("feast", "uvicorn", "starlette", "fastapi")
    )
    output = capsys.readouterr().out + server_logs
    for canary in CANARIES:
        assert canary not in output
    assert len(_event_lines(output)) == 3


def test_one_record_per_request_on_a_real_uvicorn_server(store, monkeypatch, capsys):
    import uvicorn

    monkeypatch.delenv(sl.LOG_LEVEL_ENV, raising=False)
    app = RestRegistryServer(store).app
    sock = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    sock.bind(("127.0.0.1", 0))
    port = sock.getsockname()[1]
    # Same Config arguments start_server uses in Data Registry mode.
    server = uvicorn.Server(uvicorn.Config(app, **sl.uvicorn_log_kwargs()))
    thread = threading.Thread(
        target=server.run, kwargs={"sockets": [sock]}, daemon=True
    )
    thread.start()
    try:
        deadline = time.time() + 15
        while not server.started and time.time() < deadline:
            time.sleep(0.05)
        assert server.started
        startup = capsys.readouterr()
        startup_lines = [ln for ln in (startup.out + startup.err).splitlines() if ln]
        assert startup_lines
        for line in startup_lines:  # Uvicorn's own messages are JSON too
            assert json.loads(line)["logger"].startswith("uvicorn")
        for i in range(3):
            urllib.request.urlopen(
                f"http://127.0.0.1:{port}/v1/config", timeout=5
            ).read()
        time.sleep(0.3)
    finally:
        server.should_exit = True
        thread.join(timeout=10)
        sock.close()
    output = capsys.readouterr()
    text = output.out + output.err
    assert len(_event_lines(text)) == 3
    for line in filter(None, text.splitlines()):
        json.loads(line)  # every line the server wrote parses as JSON
    assert "HTTP/1.1" not in text  # uvicorn's own access log line is off
