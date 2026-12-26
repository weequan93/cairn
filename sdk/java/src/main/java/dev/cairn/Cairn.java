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
import java.util.ArrayList;
import java.util.Collection;
import java.util.HashMap;
import java.util.LinkedHashMap;
import java.util.Map;
import java.util.UUID;

/**
 * A bounded asynchronous client. While Cairn cannot be reached the queue is kept
 * and sent later. Handle lost logs and delivery failures at flush or close.
 */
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
    private static final long MAX_WAIT = 30_000;
    // While someone waits for a flush, this many failures in a row end the wait.
    private static final int FLUSH_TRIES = 4;
    private long queuedBytes, submitted, delivered, target, misses, urgent;
    private boolean closed, stopped;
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

    /** Returns the log ID, or an empty string when the log could not be queued. */
    public String log(Instant timestamp, String level, String message, String traceId,
                      Map<String, ?> attributes) {
        try {
            return add(timestamp, level, message, traceId, attributes);
        } catch (EventTooLarge e) {
            lost(new IOException(e));
            return "";
        }
    }

    private void lost(IOException problem) {
        synchronized (pending) {
            if (failure == null) failure = problem;
        }
    }

    private static String encode(Map<String, ?> event) {
        try {
            return JSON.toJson(event);
        } catch (RuntimeException | StackOverflowError e) {
            // NaN, dates and types closed to reflection must not cost the log.
            var copy = new HashMap<String, Object>(event);
            copy.put("attributes", plain(event.get("attributes"), 0));
            return JSON.toJson(copy);
        }
    }

    private static Object plain(Object value, int depth) {
        if (depth > 20) return "<too deep>";
        if (value == null || value instanceof String || value instanceof Boolean) return value;
        if (value instanceof Map<?, ?> map) {
            var copy = new LinkedHashMap<String, Object>();
            map.forEach((k, v) -> copy.put(String.valueOf(k), plain(v, depth + 1)));
            return copy;
        }
        if (value instanceof Collection<?> items) {
            var copy = new ArrayList<Object>();
            items.forEach(v -> copy.add(plain(v, depth + 1)));
            return copy;
        }
        if (value instanceof Number n && !Double.isNaN(n.doubleValue()) && !Double.isInfinite(n.doubleValue())) return n;
        try {
            return String.valueOf(value);
        } catch (RuntimeException e) {
            return "<" + value.getClass().getName() + ">";
        }
    }

    String add(Instant timestamp, String level, String message, String traceId,
               Map<String, ?> attributes) {
        String id = System.currentTimeMillis() + "-" + UUID.randomUUID();
        byte[] data = (encode(Map.of(
                "log_id", id, "timestamp", timestamp.toString(), "service", service,
                "level", level, "message", String.valueOf(message), "trace_id", traceId == null ? "" : traceId,
                "attributes", attributes == null ? Map.of() : attributes)) + "\n").getBytes(StandardCharsets.UTF_8);
        if (data.length > 480 * 1024) throw new EventTooLarge();
        synchronized (pending) {
            if (closed) throw new IllegalStateException("Client closed");
            if (pending.size() >= 2048 || queuedBytes + data.length > 8 * MIB) {
                lost(new IOException("Cairn queue full"));
                return "";
            }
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
                    if (stopped) return;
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

    // Keeps trying while Cairn cannot be reached: the queue holds what is logged
    // meanwhile. Only a refusal, or close giving up, ends it.
    private void send(byte[] bytes, int count) throws IOException, InterruptedException {
        HttpRequest request = HttpRequest.newBuilder(endpoint).timeout(Duration.ofSeconds(10))
                .header("Authorization", "Bearer " + token)
                .header("Idempotency-Key", UUID.randomUUID().toString())
                .header("Content-Type", "application/x-ndjson")
                .POST(HttpRequest.BodyPublishers.ofByteArray(bytes)).build();
        long delay = 250, seen;
        synchronized (pending) {
            seen = urgent;
        }
        while (true) {
            long after = attempt(request, count);
            if (after < 0) return;
            synchronized (pending) {
                misses++;
                pending.notifyAll();
                long until = System.nanoTime() + Math.max(delay, after) * 1_000_000;
                while (!stopped && urgent == seen) {
                    long left = (until - System.nanoTime()) / 1_000_000;
                    if (left <= 0) break;
                    pending.wait(left);
                }
                if (stopped) return;
                delay = urgent == seen ? Math.min(delay * 2, MAX_WAIT) : 250;
                seen = urgent;
            }
        }
    }

    /** Returns -1 when the batch is stored, or how long to wait at least before trying again. */
    private long attempt(HttpRequest request, int count) throws IOException, InterruptedException {
        HttpResponse<String> response;
        try {
            response = client.send(request, HttpResponse.BodyHandlers.ofString());
        } catch (IOException e) {
            return 0;
        }
        int status = response.statusCode();
        if (status == 200) {
            try {
                if (response.body().isBlank()) return 0;
                var ack = JsonParser.parseString(response.body()).getAsJsonObject();
                if (ack.get("rejected").getAsInt() != 0 ||
                    ack.get("accepted").getAsInt() + ack.get("duplicates").getAsInt() != count)
                    throw new IOException("Incomplete batch acknowledgement");
                if (ack.has("truncated") && ack.get("truncated").getAsInt() > 0)
                    throw new IOException("Server truncated fields in accepted records");
                return -1;
            } catch (JsonSyntaxException e) {
                return 0;
            }
        }
        if (status != 408 && status != 429 && status < 500) throw new IOException("Cairn returned HTTP " + status);
        String retry = response.headers().firstValue("Retry-After").orElse("");
        return retry.matches("[0-9]{1,6}") ? Math.min(30, Long.parseLong(retry)) * 1000 : 0;
    }

    // Holds the lock. Fails after several failed attempts in a row; the logs stay queued.
    private void await() throws IOException {
        long checkpoint = target = submitted;
        urgent++;
        pending.notifyAll();
        long settled = delivered, missed = misses;
        while (delivered < checkpoint) {
            try {
                pending.wait();
            } catch (InterruptedException e) {
                Thread.currentThread().interrupt();
                throw new IOException("Cairn flush interrupted", e);
            }
            if (delivered != settled) {
                settled = delivered;
                missed = misses;
            } else if (misses - missed >= FLUSH_TRIES) {
                throw new Unreachable(checkpoint - delivered);
            }
        }
    }

    private static final class Unreachable extends IOException {
        Unreachable(long waiting) {
            super("Cairn could not be reached, " + waiting + " logs are waiting");
        }
    }

    private void report() throws IOException {
        IOException error = failure;
        failure = null;
        if (error != null) throw error;
    }

    public void flush() throws IOException {
        synchronized (pending) {
            await();
            report();
        }
    }

    @Override public void close() throws IOException {
        synchronized (pending) {
            closed = true;
            try {
                await();
            } catch (Unreachable e) {
                stopped = true;
                long left = submitted - delivered;
                delivered = submitted;
                pending.clear();
                pending.notifyAll();
                throw new IOException("Cairn could not be reached, " + left + " logs were not sent", e);
            }
            report();
        }
    }
}
