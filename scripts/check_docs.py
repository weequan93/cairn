"""Check generated manual navigation, fragments, local assets and offline constraints."""
from collections import Counter
from html import unescape
from html.parser import HTMLParser
import json
from pathlib import Path
import re
from urllib.parse import unquote, urlsplit

from agent_eval import MAX_READS, MAX_RETRIES, NATIVE_VIEW_BYTES
from incident_drills import CASES as INCIDENTS, LARGE_TRACE, VENDOR_COLUMNS

ROOT = Path(__file__).resolve().parents[1]
SITE = ROOT / "site/docs"
GUIDE = ROOT / "console/guide"
SHARED = {"main.js": "site/assets/js/main.js", "css/fonts.css": "site/assets/css/fonts.css", **{
    name + ".css": f"site/assets/css/{name}.css" for name in ("styles", "tokens", "app", "docs")}}
errors = []


class Document(HTMLParser):
    def __init__(self, path):
        super().__init__()
        self.path = path
        self.offline = path.parent == GUIDE
        self.ids = Counter()
        self.links = []
        self.active = []
        self.title_count = 0
        self.feed(path.read_text(encoding="utf-8"))
        self.close()

    def fail(self, msg):
        errors.append(f"{self.path.relative_to(ROOT)}: {msg}")

    def handle_starttag(self, tag, attrs):
        attrs = dict(attrs)
        if "id" in attrs:
            self.ids[attrs["id"]] += 1
        if tag == "h1":
            self.title_count += 1
        if tag == "a" and attrs.get("aria-current") == "page":
            self.active.append(attrs.get("href"))
        if self.offline and ("style" in attrs or any(k.startswith("on") for k in attrs)
                             or tag == "style" or tag == "script" and "src" not in attrs):
            self.fail(f"inline content incompatible with CSP on <{tag}>")
        attr = "href" if tag in ("a", "link") else "src"
        if attr in attrs:
            self.links.append((tag, attrs[attr]))

    def check(self, docs):
        if self.title_count != 1 or self.ids["main"] != 1:
            self.fail("expected a unique main section and page title")
        if self.offline and self.active != [self.path.name]:
            self.fail("invalid active guide link")
        for key, count in self.ids.items():
            if count > 1:
                self.fail(f"duplicate id {key}")
        for tag, href in self.links:
            if not href:
                self.fail(f"empty {tag} link")
                continue
            url = urlsplit(href)
            if url.scheme or url.netloc:
                if url.scheme not in ("https", "http", "mailto"):
                    self.fail(f"unsupported link {href}")
                if tag != "a":
                    self.fail(f"external resource {href}")
                continue
            path = unquote(url.path)
            if path.startswith("/"):
                target = ROOT / path.lstrip("/")
            elif path:
                target = (self.path.parent / path).resolve()
            else:
                target = self.path
            if target.is_dir():
                target = target / "index.html"
            if self.offline:
                if not target.is_relative_to(ROOT / "console"):
                    self.fail(f"link outside embedded console {href}")
                    continue
                relative = target.relative_to(ROOT / "console").as_posix()
                if relative in SHARED:
                    target = ROOT / SHARED[relative]
            if not target.is_relative_to(ROOT) or not target.is_file():
                self.fail(f"broken link {href}")
            if url.fragment and target in docs and unquote(url.fragment) not in docs[target].ids:
                self.fail(f"missing fragment {href}")


def check_fonts():
    css = ROOT / "site/assets/css/fonts.css"
    expected = {"../fonts/inter.woff2", "../fonts/jetbrains-mono.woff2"}
    if set(re.findall(r'url\("([^"]+)"\)', css.read_text())) != expected:
        errors.append("fonts.css: expected local Inter and JetBrains Mono")
    for name in expected:
        font = css.parent / name
        if not font.is_file() or font.read_bytes()[:4] != b"wOF2":
            errors.append(f"invalid bundled font {name}")
        if not font.with_name(font.stem + "-LICENSE.txt").is_file():
            errors.append(f"missing license for {name}")


def check_site_examples():
    """Commands copied from the public site must match the verified guide."""
    homepage = (ROOT / "site/index.html").read_text(encoding="utf-8")
    samples = {"curl": "http", "vec": "server", "dock": "docker",
               "k8s": "k8s", "otel": "otel", "loki": "loki"}
    for tab, name in samples.items():
        manual = (ROOT / f"docs/connect-{name}.md").read_text(encoding="utf-8")
        commands = re.findall(r"```sh\n(.*?)\n```", manual, re.S)
        sample = re.search(rf'<pre [^>]*id="c-{tab}">(.*?)</pre>', homepage, re.S)
        if not commands or not sample or unescape(sample[1]) != commands[0]:
            errors.append(f"site/index.html: update {tab} example from connect-{name}.md")
        if f'href="docs/connect-{name}.html"' not in homepage:
            errors.append(f"site/index.html: missing {name} guide")


def check_prices():
    """The public price list must say what the server enforces."""
    page = (ROOT / "site/pricing.html").read_text(encoding="utf-8")
    plans = re.findall(r'\{ID: "(\w+)", Name: "(\w+)",(.*?)\}', (ROOT / "plans.go").read_text(encoding="utf-8"))
    shown = dict(re.findall(r'data-plan="(\w+)">(.*?)</article>', page, re.S))
    if {plan[0] for plan in plans} != set(shown) or not plans:
        errors.append("site/pricing.html: plans differ from plans.go")
        return
    for plan, name, limits in plans:
        value = {key: int(n.replace("_", "")) for key, n in re.findall(r"(\w+): ([\d_]+)", limits)}
        price = value.get("PriceUSD", 0)
        expected = [f">{name}<", f"${price}<", f"写入 {value['BytesMonthly'] // 10**9} GB<", f"查询 {value['QueriesMonthly']:,} 次<",
                    f"保留 {value['RetentionDays']} 天<", f">{value['Members']} 名成员<"]
        if price:
            expected.append(f"${price * 10}，")
        errors.extend(f"site/pricing.html: {plan} should say {text!r}" for text in expected if text not in shown[plan])
        if ("告警" in shown[plan]) != ("Alerts: true" in limits):
            errors.append(f"site/pricing.html: {plan} is wrong about alerts")


def check_review():
    """Ensure the traceability table still points to real code and tests."""
    review = (ROOT / "docs/13-requirements-review.md").read_text(encoding="utf-8")
    sections = re.findall(r"^\| (F[1-7]) ", review, re.M)
    if sorted(sections) != [f"F{i}" for i in range(1, 8)]:
        errors.append("review: expected exactly one row for each console area F1–F7")
    defined = set()
    for path in ROOT.glob("*_test.go"):
        defined.update(re.findall(r"^func ((?:Test|Fuzz)\w+)\(", path.read_text(), re.M))
    cited = set(re.findall(r"`((?:Test|Fuzz)\w+)`", review))
    if not cited or cited - defined:
        errors.append(f"review: missing or unknown Go test references {sorted(cited - defined)}")
    for name in re.findall(r"`([\w./-]+(?:\.(?:go|js|cjs|sql|py)|/))`", review):
        if name.startswith("/") or (ROOT / name).exists():
            continue
        errors.append(f"review: missing implementation {name}")
    return len(cited)


def valid_native_view(row):
    size = row.get("largest_view_bytes")
    if type(row["tool_bytes"]) is not int or row["tool_bytes"] <= 0:
        return False
    visible = row.get("visible_tool_bytes")
    calls = row["tool_calls"]
    if type(size) is not int or type(visible) is not int or not 0 < size <= min(NATIVE_VIEW_BYTES, visible):
        return False
    labeled = row.get("structured_traces", 0)
    numbered = row.get("labeled_fields", 0)
    shortened = row.get("excerpted_reads", 0)
    if type(labeled) is not int or not 0 <= labeled <= calls.count("get_trace_detail"):
        return False
    if (type(numbered) is not int or not 0 <= numbered <= calls.count("fetch_full_payload")
            or numbered and "get_trace_detail" not in calls):
        return False
    if type(shortened) is not int or not 0 <= shortened <= len(calls) - labeled - numbered:
        return False
    if visible > size * len(calls):
        return False
    # Field names and chronological labels may make a result larger. Unchanged reads must preserve
    # the actual wire size, and excerpts by themselves can only reduce it.
    if labeled or numbered:
        return True
    return visible < row["tool_bytes"] if shortened else visible == row["tool_bytes"]


def check_recovery_load(path, evaluation):
    samples = json.loads(path.read_text(encoding="utf-8"))
    if Counter(r["native"]["native_limit"] for r in samples) != Counter((400, 2048)):
        errors.append(f"{path.name}: incomplete recovery evaluations")
    for sample in samples:
        run = sample["native"]
        calls = run["tool_calls"]
        attempts = run["native_retries"]
        if (sample["events"] != 900_450 or sample["after_kill_retry"] != sample["events"]
                or sample["oom"] or run["events"] != sample["events"] or not valid_native_view(run)
                or run["generated_errors"] != {"api": 3095, "billing": 3094, "queue": 3094}
                or run["service"] != "api" or type(run["count"]) is not int or run["count"] != 3095
                or run["mode"] != "native" or not all(run[k] is True for k in ("exact", "grounded", "correct", "native_finish"))
                or not {"get_log_schema", "query_logs"} <= set(calls) or len(calls) > 8 or len(attempts) > 3
                or run["native_turns"] != len(calls) + len(attempts) + 1):
            errors.append(f"{path.name}: inconsistent crash recovery measurements")
        line = (f"| {run['native_limit']:,} | {run['events']:,} | {run['service']} | {run['count']:,} | "
                f"{len(calls)} | {len(attempts)} | {run['tool_bytes']:,} |")
        if line not in evaluation:
            errors.append(f"{path.name}: expected {line}")


def check_native_series(path, evaluation, report, expected, label):
    """Validate the recorded tool budget and documentation for each supplemental suite."""
    rows, submitted = report["cases"], report["submissions"]
    if any([(r["case"], r["native_limit"]) for r in records] != expected for records in (rows, submitted)):
        errors.append(f"{path.name}: unexpected integration case order or model limit")
        return False
    readings, retries = 0, 0
    for row in rows:
        calls = row["tool_calls"]
        attempts = row["native_retries"]
        readings += len(calls)
        retries += len(attempts)
        if (row["mode"] != "native" or row["model"] != "qwen3:4b" or "stop" in row
                or row["suite"] != "incidents" or row["events"] <= 0
                or not 0 < row["output_tokens"] <= row["native_turns"] * row["native_limit"]
                or not all(row[k] is True for k in ("native_finish", "correct", "exact", "grounded"))
                or not 1 <= len(calls) <= 8 or len(attempts) > 3 or not valid_native_view(row)
                or not set(calls) <= {"get_log_schema", "query_logs", "get_trace_detail", "fetch_full_payload"}
                or row["native_turns"] != len(calls) + len(attempts) + 1):
            errors.append(f"{path.name}: invalid native result for {row['case']}")
    stats = report["summary"]
    expected_stats = dict(correct=len(expected), total=len(expected), reads=readings, retries=retries,
                          turns=readings + retries + len(expected), seconds=round(sum(r["seconds"] for r in rows), 2),
                          reasons=Counter(reason for row in rows for reason in row["native_retries"]),
                          tool_feedback=Counter(code for row in rows for code in row.get("tool_errors", [])))
    for key in ("tool_bytes", "input_tokens", "output_tokens"):
        expected_stats[key] = sum(row[key] for row in rows)
    if any(stats.get(key) != value for key, value in expected_stats.items()):
        errors.append(f"{path.name}: incorrect integration summary")
    line = f"{label}合计 {len(expected)}/{len(expected)}，共 {readings} 次 MCP 读取，{retries} 次被拒绝后重新生成的回复"
    if line not in evaluation:
        errors.append(f"{path.name}: expected {line}")
    return True


def check_native_integrations(path, evaluation):
    """Check the supplemental cases independently from the main 22-case rounds."""
    from test_native_integrations import RANKINGS

    report = json.loads(path.read_text(encoding="utf-8"))
    rows, submitted = report["cases"], report["submissions"]
    expected = [(case, limit) for limit in (400, 2048) for _ in range(5)
                for case in ("restricted-trace", "scoped-cause")]
    expected += [("error-spike", 400)] * len(RANKINGS)
    expected += [("java-logback", 400), ("java-logback", 2048), ("cleanup", 400), ("untrusted-log", 2048)]
    expected += [("wide-vendor", 400), ("wide-vendor", 2048)]
    expected += [(case, limit) for limit in (400, 2048) for case in ("reused-first", "reused-last")]
    expected += [("upstream-html", 400), ("upstream-html", 2048)]
    expected += [("encoding", limit) for _ in range(4, 12) for limit in (400, 2048)]
    deliveries = {"otlp": "File is not a zip file",
                  "loki": "Compressed file ended before the end-of-stream marker was reached",
                  "bulk": "mismatched tag: line 3, column 2"}
    expected += [(source + "-delivery", limit) for source in deliveries for limit in (400, 2048)]
    if not check_native_series(path, evaluation, report, expected, "补充演练"):
        return
    offsets = iter(offset for offset in range(4, 12) for _ in range(2))
    for row, submission in zip(rows, submitted):
        calls = row["tool_calls"]
        answer = submission["finish"]
        if row["case"] == "wide-vendor" and (
                row["events"] != 48 or row.get("excerpted_reads", 0) < 1 or answer.get("service") != "payout"
                or answer.get("exception") not in {f"missing {name}" for name in VENDOR_COLUMNS}):
            errors.append(f"{path.name}: incorrect payout import result")
        if row["case"] in ("reused-first", "reused-last"):
            reason = "429: Too Many Requests" if row["case"] == "reused-first" else "503: Service Unavailable"
            if (row["events"] <= 50_000 or "fetch_full_payload" not in calls
                    or answer.get("exception") != f"HTTP Error {reason}"):
                errors.append(f"{path.name}: incorrect HTTP retry after ID reuse")
        if row["case"] == "upstream-html" and (
                row["events"] != 24 or row.get("excerpted_reads", 0) < 1
                or answer.get("service") not in ("payments", "billing", "subscriptions")
                or answer.get("exception") != "HTTP Error 502: Bad Gateway"):
            errors.append(f"{path.name}: incorrect proxy diagnosis")
        if row["case"] == "encoding":
            offset = next(offsets)
            if (row["source"] != "otlp" or not answer.get("service")
                    or answer.get("exception") != f"'utf-8' codec can't decode byte 0xff in position {offset}: invalid start byte"):
                errors.append(f"{path.name}: incorrect decoder message or byte offset {offset}")
        if row["case"].endswith("-delivery"):
            source = row["case"].removesuffix("-delivery")
            if (row["source"] != source or row["events"] != 20 or "fetch_full_payload" not in calls
                    or answer.get("service") not in {"intake", "catalog", "inventory", "shipping"}
                    or answer.get("exception") != deliveries[source]):
                errors.append(f"{path.name}: incorrect {source} partner delivery diagnosis")
        if row["case"] == "restricted-trace" and answer != {"service": "unknown", "exception": "unknown"}:
            errors.append(f"{path.name}: incorrect hidden cause")
        if row["case"] == "scoped-cause" and answer.get("exception") != "database is locked":
            errors.append(f"{path.name}: missing visible cause")
        if row["case"] == "java-logback" and not re.fullmatch(r'For input string: "[0-9]+[.][0-9]+"',
                                                              answer.get("exception", "")):
            errors.append(f"{path.name}: lost Logback exception text")
    rankings = [(s["finish"]["service"], s["finish"]["count"]) for s in submitted if s["case"] == "error-spike"]
    if rankings != list(RANKINGS) or any(type(count) is not int for _, count in rankings):
        errors.append(f"{path.name}: incorrect service ranking")
    for key in ("downloads", "independent"):
        cold = report[key]
        if ([(c["case"], c["events"]) for c in cold] != [("cleanup", 126), ("untrusted-log", 24)]
                or any(c["model"] != (key == "downloads") or c["downloaded_bytes"] <= 0
                       or c["queries"] < 2 or not c["correct"] for c in cold)):
            errors.append(f"{path.name}: missing cold object read or recovery result")


def check_native_chains(path, evaluation):
    """Two separate questions must recover distinct exceptions on each shared trace."""
    report = json.loads(path.read_text(encoding="utf-8"))
    failures = {
        "quota": ("database or disk is full", "cannot rollback - no transaction is active"),
        "fallback": ("HTTP Error 503: Service Unavailable", None),
        "retry": ("HTTP Error 429: Too Many Requests", "HTTP Error 502: Bad Gateway"),
        "handoff": (None, "UNIQUE constraint failed: failed_deliveries.delivery_id"),
        "shared": ("HTTP Error 409: Conflict", "HTTP Error 422: Unprocessable Entity"),
        "collision": ("HTTP Error 429: Too Many Requests", "HTTP Error 503: Service Unavailable"),
        "refresh": ("unexpected end of data", "HTTP Error 504: Gateway Timeout"),
    }
    expected = [(case + "-" + stage, limit) for case in failures for limit in (400, 2048)
                for stage in ("original", "recovery")]
    if not check_native_series(path, evaluation, report, expected, "分阶段演练"):
        return
    for offset, (case, messages) in enumerate(failures.items()):
        group = slice(offset * 4, offset * 4 + 4)
        answers = [item["finish"] for item in report["submissions"][group]]
        service = answers[0].get("service")
        if case == "shared":
            valid = (service in ("settlement", "invoicing", "accounting")
                     and answers[1].get("service") in ("reconcile", "compensation", "adjustments"))
        elif case == "collision":
            valid = (service in ("ledger", "inventory", "fulfilment", "catalog", "payments", "shipping")
                     and answers[1].get("service") == service)
        elif case == "handoff":
            valid = (service in ("inbound", "imports", "intake")
                     and answers[1].get("service") in ("quarantine", "redrive", "backlog"))
        else:
            valid = (service in ("pricing", "billing", "catalog", "fulfilment")
                     and answers[1].get("service") == service)
        if not valid or answers[:2] != answers[2:]:
            errors.append(f"{path.name}: conflicting diagnoses for {case}")
        for row, answer, message in zip(report["cases"][group], answers, messages * 2):
            separate = (case in ("shared", "collision", "handoff")
                        or row["case"] in ("fallback-original", "refresh-recovery", "retry-recovery"))
            if (row["events"] != {"retry": 50_006, "shared": 50_002, "collision": 50_027}.get(case, 6)
                    or (separate and "fetch_full_payload" not in row["tool_calls"])
                    or row["source"] != {"handoff": "python-logging", "quota": "otlp"}.get(case, "ndjson")
                    or set(answer) != {"service", "exception"}):
                errors.append(f"{path.name}: incorrect trace or answer shape for {row['case']}")
            if case == "handoff" and message is None:
                if not re.fullmatch(r"Bad CRC-32 for file 'orders-[0-9]{2}\.csv'", answer.get("exception", "")):
                    errors.append(f"{path.name}: incorrect delivery filename or CRC error")
            elif message is None:
                # The generated cache stops after a random number of numeric entries.
                pos = re.fullmatch(r"Expecting value: line 1 column (\d+) \(char (\d+)\)",
                                   answer.get("exception", ""))
                if not pos or int(pos[1]) != int(pos[2]) + 1 or int(pos[2]) not in range(14, 37, 2):
                    errors.append(f"{path.name}: invalid cache parser position")
            elif answer.get("exception") != message:
                errors.append(f"{path.name}: incorrect failure stage for {row['case']}")


def check_native_commands(path, evaluation):
    """Check the trace CLI separately from unpinned end-to-end diagnoses."""
    from test_incident_chains import CASES as paired
    from test_investigate import CONFLICT_CASES, LONG_MESSAGES, RETRY_LAYOUTS, RETRY_SIZES, UNAVAILABLE_STAGES

    report = json.loads(path.read_text(encoding="utf-8"))
    if report.get("model") != "qwen3:4b":
        errors.append(f"{path.name}: unexpected model")

    cases = [name for name in INCIDENTS if name != "error-spike"]
    cases.extend(("otlp-delivery", "bulk-delivery", "loki-delivery"))
    cases.extend(f"{case}-{stage}" for case in paired for stage in ("original", "recovery"))
    cases.extend(("reused-first", "reused-last", "custom-id"))
    cases.extend(LONG_MESSAGES)
    retries = [f"{layout}-{side}" for layout in RETRY_LAYOUTS for side in ("first", "last")]
    cases.extend(retries)
    cases.extend(f"unavailable/{case}/{stage}" for case, stages in UNAVAILABLE_STAGES.items() for stage in stages)
    grid = [f"{a}/{b}-{side}" for a in RETRY_SIZES for b in RETRY_SIZES for side in ("first", "last")]
    grid.extend(f"conflict/{a}/{b}/{kind}/{side}-attempt" for a, b, kind in CONFLICT_CASES for side in ("first", "last"))
    missing = {"restricted-trace", "clipped-traceback", "clipped-attributes"}
    fields = {"message", "attributes.error", "attributes.error.message", "attributes.exception",
              "attributes.exception.message"}

    for group, label, names in (("native_all", "单条 Trace 命令", cases), ("retry_grid", "重试布局", grid)):
        section = report[group]
        rows = section["runs"]
        expected = [(name, n) for n in (400, 2048) for name in names]
        if len(names) != len(set(names)) or [(r["case"], r["limit"]) for r in rows] != expected:
            errors.append(f"{path.name}: incorrect {group} cases or limits")
            continue
        matched = reads = regenerated = 0
        for row in rows:
            case, field, count, retry = row["case"], row["field"], row["reads"], row["retries"]
            unavailable = case.startswith(("unavailable/", "conflict/")) or case in missing
            status = "unverified" if unavailable else "no_visible_events" if case == "missing-trace" else "matched"
            if (type(row["limit"]) is not int or row["status"] != status
                    or row.get("submitted") is not True or row.get("reported_unknown") is not (status != "matched")
                    or type(count) is not int or not 1 <= count <= MAX_READS
                    or type(retry) is not int or not 0 <= retry <= MAX_RETRIES):
                errors.append(f"{path.name}: incorrect status or tool budget for {case}")
                continue
            if status == "matched":
                matched += 1
                if (not isinstance(field, str) or field not in fields
                        or (group == "retry_grid" or case in retries) and field != "attributes.error"):
                    errors.append(f"{path.name}: incorrect diagnostic field for {case}")
            elif field is not None or (case != "clipped-attributes" and count != 1):
                errors.append(f"{path.name}: unexpected evidence for {case}")
            reads += count
            regenerated += retry
        totals = dict(checked=len(rows), matched=matched, withheld=len(rows) - matched, reads=reads, retries=regenerated)
        if section["summary"] != totals or not all(type(n) is int for n in section["summary"].values()):
            errors.append(f"{path.name}: incorrect {group} summary")
        line = (f"{label}合计 {len(rows)}/{len(rows)}，其中 {matched} 次匹配原文、{len(rows) - matched} 次未给出诊断，"
                f"共 {reads} 次 MCP 读取，{regenerated} 次被拒绝后重新生成的回复")
        if line not in evaluation:
            errors.append(f"{path.name}: expected {line}")


def check_measurements():
    """Cross-check published MCP totals against the shipped, per-case results."""
    evaluation = (ROOT / "docs/11-evaluation.md").read_text(encoding="utf-8")
    manifest = (ROOT / "scripts/package.py").read_text(encoding="utf-8").splitlines()
    version = re.search(r'^const version = "([^"]+)"', (ROOT / "main.go").read_text(), re.M)[1]
    reports = sorted((ROOT / "docs/measurements").glob("[0-9]*-*.json"))
    primary = []
    for group in ("load", "integrations", "chains", "commands"):
        if not any(p.name == f"{version}-native-{group}.json" for p in reports):
            errors.append(f"missing native {group} evaluation for {version}")
    for suite in ("native", "incidents", "large"):
        for limit in (400, 2048):
            required = f"{version}-mcp-{suite}-{limit}.json"
            if not any(p.name == required for p in reports):
                errors.append(f"missing native evaluation: {required}")
    for path in reports:
        if str(path.relative_to(ROOT)) not in manifest:
            errors.append(f"{path.name}: missing from release files")
        if path.name.endswith("-native-integrations.json"):
            check_native_integrations(path, evaluation)
            continue
        if path.name.endswith("-native-chains.json"):
            check_native_chains(path, evaluation)
            continue
        if path.name.endswith("-native-commands.json"):
            check_native_commands(path, evaluation)
            continue
        if path.name.endswith("-native-load.json"):
            check_recovery_load(path, evaluation)
            continue
        release, sep, mode = path.stem.partition("-mcp-")
        if not sep:
            continue
        rows = json.loads(path.read_text(encoding="utf-8"))
        cases = Counter(row["case"] for row in rows)
        large = mode.startswith("large-")
        incident_suite = large or mode.startswith("incidents-")
        required_cases = set(INCIDENTS) if incident_suite else {"migration", "constraint", "archive"}
        if large:
            required_cases = {"long-trace"}
        elif mode == "incidents-order":
            required_cases -= {"python-logging", "retry-first"}
        elif mode in {"incidents-initial", "incidents-revision", "incidents-expanded",
                      "incidents-default", "incidents-compact", "incidents-repeat"}:
            required_cases -= {"scoped-cause", "cleanup", "python-logging", "retry-first"}
            if mode == "incidents-initial":
                required_cases -= {"restricted-trace", "localized"}
        if set(cases) != required_cases or len(set(cases.values())) != 1:
            errors.append(f"{path.name}: incomplete incident runs")
        passed = sum(row["correct"] for row in rows)
        calls = sum(len(row["tool_calls"]) for row in rows)
        totals = [sum(row[field] for row in rows) for field in ("tool_bytes", "input_tokens", "output_tokens")]
        if incident_suite or mode in ("native-400", "native-2048"):
            reads = {"get_log_schema", "query_logs", "get_trace_detail", "fetch_full_payload"}
            final = release == version and mode.rsplit("-", 1)[-1] in ("400", "2048")
            if final:
                if passed != len(rows):
                    errors.append(f"{path.name}: a release case failed")
                if any(n != (1 if large else 2) for n in cases.values()):
                    errors.append(f"{path.name}: unexpected number of rounds")
                if not large:
                    primary.extend(rows)
            for row in rows:
                count = len(row["tool_calls"])
                retries = len(row["native_retries"])
                if (row["mode"] != "native" or not set(row["tool_calls"]) <= reads
                        or row["native_limit"] not in (400, 2048)
                        or (mode.rsplit("-", 1)[-1].isdecimal() and not mode.endswith(f"-{row['native_limit']}"))
                        or (incident_suite and (row["suite"] != "incidents" or not row["events"]
                                               or row["correct"] != (row["exact"] and row["grounded"])))
                        or (large and (row["events"] != LARGE_TRACE + 20 or not row.get("excerpted_reads")))
                        or (final and not incident_suite and (row.get("suite") != "checkout" or row.get("events") != 19
                                                             or not row.get("exact") or not row.get("grounded")))
                        or (final and (not all(row.get(k) is True for k in ("correct", "exact", "grounded"))
                                       or row.get("model") != "qwen3:4b" or row["output_tokens"] <= 0
                                       or not valid_native_view(row)))
                        or not isinstance(row["native_retries"], list)
                        or count > 8 or retries > 3
                        or row["native_turns"] != count + retries + 1
                        or row["output_tokens"] > row["native_limit"] * row["native_turns"]
                        or (row["correct"] and (not count or row["native_finish"] is not True or "stop" in row))):
                    errors.append(f"{path.name}: inconsistent native call record for {row['case']}")
        expected = (f"| `{mode}` | {passed}/{len(rows)} | {calls} | "
                    + " | ".join(f"{n:,}" for n in totals) + " |")
        if expected not in evaluation:
            errors.append(f"{path.name}: expected {expected}")
    turns = sum(row["native_turns"] for row in primary)
    reads = sum(len(row["tool_calls"]) for row in primary)
    summary = f"共 {turns} 次模型回复，包含 {reads} 次 MCP 读取与 {len(primary)} 次最终提交"
    if summary not in evaluation or f"合计 {len(primary)}/{len(primary)}" not in evaluation:
        errors.append(f"evaluation guide: expected {summary}")
    visible = sum(row.get("visible_tool_bytes", 0) for row in primary)
    largest = max((row.get("largest_view_bytes", 0) for row in primary), default=0)
    sizes = f"展示给模型的工具结果共 {visible:,} 字节，单次最多 {largest:,} 字节"
    if sizes not in evaluation:
        errors.append(f"evaluation guide: expected {sizes}")


def main():
    checks = check_review()
    check_fonts()
    check_site_examples()
    check_prices()
    check_measurements()
    sources = {p.stem if p.stem != "README" else "index" for p in (ROOT / "docs").glob("*.md")}
    manual = {"10-collectors", "12-api"}  # what customers may read
    wizard = (ROOT / "console/sources.js").read_text().split('const scenarios=[', 1)[1].split('];', 1)[0]
    scenarios = {"connect-" + id for id in re.findall(r"^\s*\['([a-z0-9]+)'", wizard, re.M)}
    diff = scenarios ^ {name for name in sources if name.startswith("connect-")}
    if diff or not scenarios:
        errors.append(f"wizard and quick start guide mismatch {sorted(diff)}")
    manual.update(scenarios)
    index = (ROOT / "docs/10-collectors.md").read_text()
    for page in scenarios:
        guide = (ROOT / "docs" / (page + ".md")).read_text()
        if f"]({page}.md)" not in index or "## 验证" not in guide or "## 排查" not in guide:
            errors.append(f"{page}: missing index link, verification or troubleshooting")
    docs = {}
    for directory, expected in ((SITE, sources), (GUIDE, manual)):
        paths = sorted(directory.glob("*.html"))
        diff = expected ^ {p.stem for p in paths}
        if diff:
            errors.append(f"{directory.name}: missing or stale pages {sorted(diff)}")
        docs.update({path: Document(path) for path in paths})
    pages = [*(ROOT / "site").glob("*.html"), *(ROOT / "site/app").glob("*.html")]
    docs.update({path: Document(path) for path in pages})
    for doc in docs.values():
        if not any(tag == "link" and href and href.endswith("/css/fonts.css") for tag, href in doc.links):
            doc.fail("missing local fonts stylesheet")
        doc.check(docs)
    for filename in ("README.md", "console/shell.js"):
        content = (ROOT / filename).read_text(encoding="utf-8")
        for href in re.findall(r'\]\(([^)]+)\)' if filename.endswith(".md") else r'href="(/console/guide/[^"]+)"', content):
            url = urlsplit(href)
            if not url.scheme and not (ROOT / url.path.lstrip("/")).exists():
                errors.append(f"{filename}: broken link {href}")
    if errors:
        raise SystemExit("\n".join(errors))
    print(f"PASS {len(sources)} public guides, {len(pages)} site and demo pages, "
          f"{len(manual)} embedded guides, {checks} review test references, links and assets")


if __name__ == "__main__":
    main()
