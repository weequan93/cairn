package dev.cairn;

import com.google.gson.JsonParser;
import com.sun.net.httpserver.HttpServer;
import java.io.IOException;
import java.net.InetAddress;
import java.net.InetSocketAddress;
import java.nio.charset.StandardCharsets;
import java.time.Instant;
import java.util.Map;
import java.util.concurrent.ConcurrentHashMap;
import java.util.concurrent.atomic.AtomicBoolean;

/** The queue survives an outage, and any attribute can be logged. */
public final class Outage {
    private static void check(boolean ok, Object detail) {
        if (!ok) throw new AssertionError(detail);
    }

    private static String failure(Cairn client, boolean close) {
        try {
            if (close) client.close(); else client.flush();
            return "";
        } catch (IOException e) {
            return e.getMessage();
        }
    }

    public static void main(String[] args) throws Exception {
        var down = new AtomicBoolean(true);
        var logs = new ConcurrentHashMap<String, String>();
        var server = HttpServer.create(new InetSocketAddress(InetAddress.getLoopbackAddress(), 0), 0);
        server.createContext("/", exchange -> {
            String body = new String(exchange.getRequestBody().readAllBytes(), StandardCharsets.UTF_8);
            if (down.get()) {
                exchange.sendResponseHeaders(503, -1);
            } else {
                var lines = body.lines().toList();
                for (String line : lines) {
                    logs.put(JsonParser.parseString(line).getAsJsonObject().get("log_id").getAsString(), line);
                }
                byte[] ack = ("{\"accepted\":" + lines.size() + ",\"duplicates\":0,\"rejected\":0}").getBytes(StandardCharsets.UTF_8);
                exchange.sendResponseHeaders(200, ack.length);
                exchange.getResponseBody().write(ack);
            }
            exchange.close();
        });
        server.start();
        try {
            var client = new Cairn("sdk-java", "http://127.0.0.1:" + server.getAddress().getPort(), "token");
            String id = client.log(Instant.now(), "INFO", "odd", null,
                    Map.of("at", Instant.EPOCH, "ratio", Double.NaN, "thread", Thread.currentThread()));
            for (int i = 0; i < 450; i++) client.log("m" + i);
            String error = failure(client, false);
            check(error.contains("451 logs are waiting"), error);
            down.set(false);
            error = failure(client, false);
            check(error.isEmpty() && logs.size() == 451, error + logs.size());
            check(logs.get(id).contains("1970-01-01T00:00:00Z") && logs.get(id).contains("NaN"), logs.get(id));
            down.set(true);
            for (int i = 0; i < 3000; i++) client.log("m" + i);
            error = failure(client, true);
            check(error.contains("logs were not sent"), error);
        } finally {
            server.stop(0);
        }
        System.out.println("PASS Java outage");
    }
}
