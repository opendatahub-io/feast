import json
import logging
import re
import sys

import pytest
from fastapi import FastAPI, HTTPException
from fastapi.testclient import TestClient

from feast.api.registry.rest import structured_logging as sl

SECRET_TOKEN = "Bearer s3cr3t-token"  # pragma: allowlist secret
SECRET_QUERY = "api_key=hunter2"  # pragma: allowlist secret
SECRET_BODY = "super-secret-body"  # pragma: allowlist secret


def _app(monkeypatch, level=None) -> TestClient:
    if level is None:
        monkeypatch.delenv(sl.LOG_LEVEL_ENV, raising=False)
    else:
        monkeypatch.setenv(sl.LOG_LEVEL_ENV, level)
    app = FastAPI()

    @app.get("/v1/{project}/things/{name}")
    def get_thing(project: str, name: str):
        if name == "missing":
            raise HTTPException(status_code=404)
        if name == "boom":
            raise HTTPException(status_code=500)
        return {"name": name}

    @app.get("/v1/crash")
    def crash():
        raise RuntimeError("unhandled")

    @app.post("/v1/echo")
    def echo(body: dict):
        return body

    app.add_middleware(sl.DataRegistryRequestLoggingMiddleware)
    return TestClient(app, raise_server_exceptions=False)


def _events(capsys) -> list[dict]:
    return [json.loads(line) for line in capsys.readouterr().out.splitlines() if line]


def test_event_schema_and_correlation(monkeypatch, capsys):
    client = _app(monkeypatch)
    client.get("/v1/proj/things/abc", headers={"x-request-id": "req-1"})
    (event,) = _events(capsys)
    assert set(event) == {
        "timestamp",
        "severity",
        "event",
        "service",
        "method",
        "request_path",
        "status",
        "duration_ms",
        "request_id",
    }
    assert re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z", event["timestamp"])
    assert event["event"] == "http_request"
    assert event["request_path"] == "/v1/proj/things/abc"
    assert event["request_id"] == "req-1"
    assert event["severity"] == "INFO"


@pytest.mark.parametrize(
    "name,status,severity",
    [("abc", 200, "INFO"), ("missing", 404, "WARNING"), ("boom", 500, "ERROR")],
)
def test_severity_follows_status(monkeypatch, capsys, name, status, severity):
    client = _app(monkeypatch)
    client.get(f"/v1/proj/things/{name}")
    (event,) = _events(capsys)
    assert (event["status"], event["severity"]) == (status, severity)


def test_generates_request_id_when_missing_or_unsafe(monkeypatch, capsys):
    client = _app(monkeypatch)
    client.get("/v1/proj/things/a")
    client.get("/v1/proj/things/a", headers={"x-request-id": "bad id\t;"})
    for event in _events(capsys):
        assert re.fullmatch(r"[0-9a-f]{32}", event["request_id"])


def test_sensitive_values_never_logged(monkeypatch, capsys):
    client = _app(monkeypatch, "DEBUG")
    client.get(
        f"/v1/secret-project/things/secret-asset?{SECRET_QUERY}",
        headers={"authorization": SECRET_TOKEN},
    )
    client.post(
        "/v1/echo", json={"k": SECRET_BODY}, headers={"authorization": SECRET_TOKEN}
    )
    out = capsys.readouterr().out
    for secret in ("s3cr3t-token", "hunter2", SECRET_BODY):
        assert secret not in out
    (event, _post) = [json.loads(line) for line in out.splitlines()]
    assert event["request_path"] == "/v1/secret-project/things/secret-asset"


@pytest.mark.parametrize(
    "level,expected",
    [
        (None, ["INFO", "WARNING", "ERROR"]),
        ("VERBOSE", ["INFO", "WARNING", "ERROR"]),  # not a level: falls back to INFO
        ("debug", ["INFO", "WARNING", "ERROR"]),
        ("WARNING", ["WARNING", "ERROR"]),
        ("ERROR", ["ERROR"]),
        ("bogus", ["INFO", "WARNING", "ERROR"]),
    ],
)
def test_level_filters_request_events(monkeypatch, capsys, level, expected):
    client = _app(monkeypatch, level)
    for name in ("abc", "missing", "boom"):
        client.get(f"/v1/proj/things/{name}")
    assert [e["severity"] for e in _events(capsys)] == expected


def test_level_mapping(monkeypatch):
    monkeypatch.setenv(sl.LOG_LEVEL_ENV, "DEBUG")
    assert sl.configured_log_level() == logging.DEBUG
    monkeypatch.setenv(sl.LOG_LEVEL_ENV, "warn")
    assert sl.configured_log_level() == logging.WARNING


def test_apply_log_level_sets_feast_and_uvicorn(monkeypatch):
    names = ("feast", "uvicorn")
    saved = [logging.getLogger(n).level for n in names]
    try:
        monkeypatch.setenv(sl.LOG_LEVEL_ENV, "ERROR")
        sl.apply_log_level()
        assert all(logging.getLogger(n).level == logging.ERROR for n in names)
    finally:
        for n, lvl in zip(names, saved):
            logging.getLogger(n).setLevel(lvl)


def test_apply_log_level_noop_when_unset(monkeypatch):
    monkeypatch.delenv(sl.LOG_LEVEL_ENV, raising=False)
    lg = logging.getLogger("feast")
    saved = lg.level
    try:
        lg.setLevel(logging.ERROR)  # as set by the CR logLevel / --log-level
        sl.apply_log_level()
        assert lg.level == logging.ERROR
    finally:
        lg.setLevel(saved)


def test_uvicorn_kwargs(monkeypatch):
    monkeypatch.delenv("DATA_REGISTRY_ENABLED", raising=False)
    assert sl.uvicorn_log_kwargs() == {}
    monkeypatch.setenv("DATA_REGISTRY_ENABLED", "true")
    kwargs = sl.uvicorn_log_kwargs()
    assert kwargs["access_log"] is False
    assert "log_level" not in kwargs
    # Uvicorn's own messages are formatted as JSON too.
    formatters = kwargs["log_config"]["formatters"]
    assert all(f["()"].endswith(".JsonLogFormatter") for f in formatters.values())
    monkeypatch.setenv(sl.LOG_LEVEL_ENV, "DEBUG")
    assert sl.uvicorn_log_kwargs()["log_level"] == "debug"
    monkeypatch.setenv(sl.LOG_LEVEL_ENV, "WARNING")
    assert sl.uvicorn_log_kwargs()["log_level"] == "warning"


def _record(msg: str, *args, exc_info=None) -> logging.LogRecord:
    return logging.LogRecord(
        "feast.test", logging.WARNING, __file__, 1, msg, args, exc_info
    )


def test_json_formatter_emits_one_line_with_the_log_fields():
    line = sl.JsonLogFormatter().format(_record('line one\nline "two" caf\u00e9'))
    assert "\n" not in line
    event = json.loads(line)
    assert set(event) == {"timestamp", "severity", "service", "logger", "message"}
    assert event["severity"] == "WARNING"
    assert event["logger"] == "feast.test"
    assert event["message"] == 'line one\nline "two" caf\u00e9'
    assert re.fullmatch(r"\d{4}-\d\d-\d\dT\d\d:\d\d:\d\d\.\d{3}Z", event["timestamp"])


def test_json_formatter_carries_exceptions_in_a_field():
    try:
        raise ValueError("boom")
    except ValueError:
        record = _record("failed", exc_info=sys.exc_info())
    line = sl.JsonLogFormatter().format(record)
    assert "\n" not in line
    assert "ValueError: boom" in json.loads(line)["exception"]


def test_json_formatter_survives_a_bad_format_string():
    line = sl.JsonLogFormatter().format(_record("%s and %s", "only one"))
    assert json.loads(line)["message"] == "%s and %s"


def test_configure_json_logging_formats_feast_loggers_as_json(capsys):
    root = logging.getLogger()
    plain = logging.StreamHandler(sys.stdout)
    plain.setFormatter(logging.Formatter("%(message)s"))
    other = logging.NullHandler()
    root.addHandler(plain)
    root.addHandler(other)
    saved_level = root.level
    try:
        root.setLevel(logging.INFO)
        sl.configure_json_logging()
        sl.configure_json_logging()  # idempotent
        logging.getLogger("feast.something").warning("hello\nworld")
    finally:
        root.removeHandler(plain)
        root.removeHandler(other)
        root.setLevel(saved_level)
    lines = [ln for ln in capsys.readouterr().out.splitlines() if ln]
    assert len(lines) == 1
    event = json.loads(lines[0])
    assert (event["logger"], event["message"]) == ("feast.something", "hello\nworld")
    assert other.formatter is None


def test_request_event_is_caller_free(monkeypatch, capsys):
    """Caller identity belongs in audit events, not request events.

    Covers headers a BFF or kube-rbac-proxy may send (token, X-User,
    X-Remote-User, cookie): none may reach the request log.
    """
    client = _app(monkeypatch, "DEBUG")
    client.get(
        "/v1/proj/things/abc",
        headers={
            "authorization": SECRET_TOKEN,
            "x-user": "alice-bff",
            "x-remote-user": "alice-proxy",
            "cookie": "session=abc123",
        },
    )
    out = capsys.readouterr().out
    for secret in ("s3cr3t-token", "alice-bff", "alice-proxy", "abc123"):
        assert secret not in out
    (event,) = [json.loads(line) for line in out.splitlines()]
    assert not {"user", "principal", "caller", "username"} & set(event)


def test_wired_into_real_server_in_data_registry_mode(monkeypatch, capsys):
    """The real RestRegistryServer emits one event per request, with the route
    template resolved for routers added via include_router."""
    from unittest.mock import MagicMock, patch

    from fastapi import APIRouter

    from feast.api.registry.rest.rest_registry_server import RestRegistryServer
    from feast.feature_store import FeatureStore

    monkeypatch.setenv("DATA_REGISTRY_ENABLED", "true")
    monkeypatch.delenv(sl.LOG_LEVEL_ENV, raising=False)
    store = MagicMock(spec=FeatureStore)
    store.project = "p"
    store.config = MagicMock()
    store.config.auth_config.type = "no_auth"
    store.config.registry.mcp = None

    def add_routes(app, *_):
        router = APIRouter()

        @router.get("/v1/{project}/things/{name}")
        def get_thing(project: str, name: str):
            return {}

        app.include_router(router)

    with (
        patch(
            "feast.api.registry.rest.rest_registry_server.register_all_routes",
            side_effect=add_routes,
        ),
        patch("feast.api.registry.rest.rest_registry_server.RegistryServer"),
        patch(
            "feast.api.registry.rest.request_metrics.start_data_registry_metrics_server"
        ),
    ):
        server = RestRegistryServer(store)

    TestClient(server.app).get("/api/v1/v1/secret-proj/things/secret-name?k=v")
    events = _events(capsys)
    assert len(events) == 1
    assert events[0]["request_path"] == "/api/v1/v1/secret-proj/things/secret-name"
    assert "k=v" not in json.dumps(events)  # the query string is never logged


def test_unhandled_exception_still_propagates_and_logs_error(monkeypatch, capsys):
    client = _app(monkeypatch)
    with pytest.raises(RuntimeError):
        TestClient(client.app, raise_server_exceptions=True).get("/v1/crash")
    (event,) = _events(capsys)
    assert (event["severity"], event["status"]) == ("ERROR", 500)
    assert event["request_path"] == "/v1/crash"


def test_non_ascii_request_id_is_replaced_not_repaired():
    scope = {"headers": [(b"x-request-id", "ab\xe9c".encode("latin-1"))]}
    assert re.fullmatch(r"[0-9a-f]{32}", sl._request_id(scope))


def test_invalid_level_warns_once(monkeypatch, caplog):
    monkeypatch.setenv(sl.LOG_LEVEL_ENV, "bogus")
    monkeypatch.setenv("DATA_REGISTRY_ENABLED", "true")
    with caplog.at_level(logging.WARNING, logger=sl.__name__):
        sl.apply_log_level()
        sl.uvicorn_log_kwargs()
        sl.DataRegistryRequestLoggingMiddleware(app=lambda *a: None)
    assert len([r for r in caplog.records if "Invalid" in r.getMessage()]) == 1


def test_request_id_returned_in_response_header(monkeypatch, capsys):
    client = _app(monkeypatch)
    supplied = client.get("/v1/proj/things/abc", headers={"x-request-id": "req-9"})
    generated = client.get("/v1/proj/things/abc")
    unsafe = client.get("/v1/proj/things/abc", headers={"x-request-id": "bad id;"})
    events = _events(capsys)
    for response, event in zip((supplied, generated, unsafe), events):
        assert response.headers["x-request-id"] == event["request_id"]
        assert len(response.headers.get_list("x-request-id")) == 1
    assert supplied.headers["x-request-id"] == "req-9"
    assert unsafe.headers["x-request-id"] != "bad id;"


def test_logging_is_untouched_outside_data_registry_mode(monkeypatch):
    """Ordinary Feast servers keep their log handlers, formatters and levels."""
    monkeypatch.delenv("DATA_REGISTRY_ENABLED", raising=False)
    monkeypatch.setenv(sl.LOG_LEVEL_ENV, "ERROR")
    root = logging.getLogger()
    plain = logging.StreamHandler(sys.stdout)
    formatter = logging.Formatter("%(message)s")
    plain.setFormatter(formatter)
    root.addHandler(plain)
    levels = {n: logging.getLogger(n).level for n in ("feast", "uvicorn")}
    try:
        from unittest.mock import MagicMock, patch

        from feast.api.registry.rest.rest_registry_server import RestRegistryServer
        from feast.feature_store import FeatureStore

        store = MagicMock(spec=FeatureStore)
        store.project = "p"
        store.config = MagicMock()
        store.config.auth_config.type = "no_auth"
        store.config.registry.mcp = None
        with (
            patch("feast.api.registry.rest.rest_registry_server.register_all_routes"),
            patch("feast.api.registry.rest.rest_registry_server.RegistryServer"),
        ):
            RestRegistryServer(store)
        assert plain.formatter is formatter
        assert {n: logging.getLogger(n).level for n in levels} == levels
        assert sl.uvicorn_log_kwargs() == {}
    finally:
        root.removeHandler(plain)


def test_health_probes_are_not_logged_but_other_health_paths_are(monkeypatch, capsys):
    client = _app(monkeypatch)

    @client.app.get("/healthz")
    def probe():
        return {}

    client.get("/healthz")  # the Kubernetes probe path
    client.get("/v1/proj/things/abc")
    assert [e["request_path"] for e in _events(capsys)] == ["/v1/proj/things/abc"]


def test_path_with_special_characters_stays_on_one_line(monkeypatch, capsys):
    client = _app(monkeypatch)
    client.get("/v1/proj/things/a%0Ab%22c")  # decodes to a newline and a quote
    out = capsys.readouterr().out
    assert len(out.splitlines()) == 1
    assert json.loads(out)["request_path"] == '/v1/proj/things/a\nb"c'
