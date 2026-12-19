package dev.cairn;

import com.google.gson.Gson;
import com.google.gson.JsonParser;
import com.google.gson.JsonSyntaxException;
import java.io.ByteArrayOutputStream;
import java.io.IOException;
import java.net.URI;
import java.net.http.HttpClient;
import java.net.http.HttpRequest;
import java.net.http.HttpResponse;
import java.nio.charset.StandardCharsets;
import java.time.Duration;
import java.time.Instant;
import java.util.ArrayDeque;
import java.util.Map;
import java.util.UUID;

/** A bounded asynchronous client. Handle delivery failures at flush or close. */
public final class Cairn implements AutoCloseable {
    static final class EventTooLarge extends IllegalArgumentException {
        EventTooLarge() {
            super("Event exceeds 480 KiB");
        }
    }

    private static final int MIB = 1024 * 1024;
    private static final Gson JSON = new Gson();
    private final String service;
    private final URI endpoint;
    private final String token;
    private final HttpClient client;
    private final ArrayDeque<byte[]> pending = new ArrayDeque<>();
    private final Thread worker;
    private long queuedBytes, submitted, delivered, target;
    private boolean closed;
    private IOException failure;

    public Cairn(String service) {
        this(service, System.getenv().getOrDefault("CAIRN_URL", "http://127.0.0.1:4318"),
             System.getenv("CAIRN_WRITE_TOKEN"));
    }

    public Cairn(String service, String origin, String token) {
        URI uri = URI.create(origin);
        if (uri.getHost() == null || uri.getUserInfo() != null ||
                uri.getRawQuery() != null || uri.getRawFragment() != null ||
                (!uri.getPath().isEmpty() && !uri.getPath().equals("/")) ||
                (!"https".equals(uri.getScheme()) && !("http".equals(uri.getScheme()) &&
                 ("localhost".equals(uri.getHost()) || "127.0.0.1".equals(uri.getHost()) ||
                  "[::1]".equals(uri.getHost()))))) {
            throw new IllegalArgumentException("Provide an HTTPS origin or a local HTTP origin");
        }
        if (service == null || service.isBlank() || service.getBytes(StandardCharsets.UTF_8).length > 128
                || token == null || token.isBlank()) {
            throw new IllegalArgumentException("Set a service and a write token");
        }
        this.service = service;
        this.endpoint = uri.resolve("/ingest/ndjson");
        this.token = token;
        this.client = HttpClient.newBuilder().connectTimeout(Duration.ofSeconds(5))
                .followRedirects(HttpClient.Redirect.NEVER).version(HttpClient.Version.HTTP_1_1).build();
        worker = new Thread(this::run, "cairn-writer");
        worker.setDaemon(true);
        worker.start();
    }

    public String log(String message) {
        return log(Instant.now(), "INFO", message, "", Map.of());
    }

    public String log(Instant timestamp, String level, String message, String traceId,
                      Map<String, ?> attributes) {
        String id = System.currentTimeMillis() + "-" + UUID.randomUUID();
        byte[] data = (JSON.toJson(Map.of(
                "log_id", id, "timestamp", timestamp.toString(), "service", service,
                "level", level, "message", message, "trace_id", traceId == null ? "" : traceId,
                "attributes", attributes)) + "\n").getBytes(StandardCharsets.UTF_8);
        if (data.length > 480 * 1024) throw new EventTooLarge();
        synchronized (pending) {
            if (closed) throw new IllegalStateException("Client closed");
            if (pending.size() >= 2048 || queuedBytes + data.length > 8 * MIB)
                throw new IllegalStateException("Cairn queue full");
            pending.add(data);
            queuedBytes += data.length;
            submitted++;
            pending.notifyAll();
        }
        return id;
    }

    private void run() {
        try {
            while (true) {
                ByteArrayOutputStream body = new ByteArrayOutputStream();
                int count = 0;
                synchronized (pending) {
                    while (pending.isEmpty() && !closed) pending.wait();
                    if (pending.isEmpty()) return;
                    long until = System.nanoTime() + 500_000_000L;
                    while (!closed && target <= delivered && pending.size() < 200 && queuedBytes < MIB) {
                        long left = until - System.nanoTime();
                        if (left <= 0) break;
                        pending.wait(Math.max(1, left / 1_000_000));
                    }
                    while (!pending.isEmpty() && count < 200 && body.size() + pending.peek().length <= MIB) {
                        byte[] data = pending.remove();
                        queuedBytes -= data.length;
                        body.writeBytes(data);
                        count++;
                    }
                }
                IOException problem = null;
                try {
                    send(body.toByteArray(), count);
                } catch (IOException | RuntimeException e) {
                    problem = new IOException("Cairn delivery failed", e);
                }
                synchronized (pending) {
                    if (failure == null) failure = problem;
                    delivered += count;
                    pending.notifyAll();
                }
            }
        } catch (InterruptedException e) {
            Thread.currentThread().interrupt();
            synchronized (pending) {
                failure = new IOException("Cairn worker interrupted", e);
                closed = true;
                delivered = submitted;
                pending.notifyAll();
            }
        }
    }

    private void send(byte[] bytes, int count) throws IOException, InterruptedException {
        HttpRequest request = HttpRequest.newBuilder(endpoint).timeout(Duration.ofSeconds(10))
                .header("Authorization", "Bearer " + token)
                .header("Idempotency-Key", UUID.randomUUID().toString())
                .header("Content-Type", "application/x-ndjson")
                .POST(HttpRequest.BodyPublishers.ofByteArray(bytes)).build();
        for (int attempt = 0; attempt < 4; attempt++) {
            long delay = 250L << attempt;
            HttpResponse<String> response;
            try {
                response = client.send(request, HttpResponse.BodyHandlers.ofString());
            } catch (IOException e) {
                if (attempt == 3) throw e;
                Thread.sleep(delay);
                continue;
            }
            int status = response.statusCode();
            if (status == 200) {
                try {
                    if (response.body().isBlank()) throw new JsonSyntaxException("Empty acknowledgement");
                    var ack = JsonParser.parseString(response.body()).getAsJsonObject();
                    if (ack.get("rejected").getAsInt() != 0 ||
                        ack.get("accepted").getAsInt() + ack.get("duplicates").getAsInt() != count)
                        throw new IOException("Incomplete batch acknowledgement");
                    if (ack.has("truncated") && ack.get("truncated").getAsInt() > 0)
                        throw new IOException("Server truncated fields in accepted records");
                    return;
                } catch (JsonSyntaxException e) {
                    if (attempt == 3) throw new IOException("Unreadable batch acknowledgement");
                    Thread.sleep(delay);
                    continue;
                }
            }
            if (attempt == 3 || (status != 408 && status != 429 && status < 500))
                throw new IOException("Cairn returned HTTP " + status);
            String retry = response.headers().firstValue("Retry-After").orElse("");
            if (retry.matches("[0-9]{1,6}")) delay = Math.min(30, Math.max(1, Long.parseLong(retry))) * 1000;
            Thread.sleep(delay);
        }
    }

    public void flush() throws IOException {
        synchronized (pending) {
            long checkpoint = target = submitted;
            pending.notifyAll();
            while (delivered < checkpoint) {
                try {
                    pending.wait();
                } catch (InterruptedException e) {
                    Thread.currentThread().interrupt();
                    throw new IOException("Cairn flush interrupted", e);
                }
            }
            if (failure != null) {
                IOException error = failure;
                failure = null;
                throw error;
            }
        }
    }

    @Override public void close() throws IOException {
        synchronized (pending) {
            closed = true;
            pending.notifyAll();
        }
        flush();
    }
}
