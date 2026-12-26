package dev.cairn;

import ch.qos.logback.classic.spi.ILoggingEvent;
import ch.qos.logback.classic.spi.ThrowableProxyUtil;
import ch.qos.logback.core.UnsynchronizedAppenderBase;
import java.io.IOException;
import java.time.Instant;
import java.util.LinkedHashMap;
import java.util.Map;

/** Configure the service in logback.xml. Connection details come from the environment. */
public final class CairnAppender extends UnsynchronizedAppenderBase<ILoggingEvent> {
    private String service = System.getenv("CAIRN_SERVICE");
    private Cairn client;

    public void setService(String service) {
        this.service = service;
    }

    @Override public void start() {
        if (isStarted()) return;
        try {
            client = new Cairn(service);
            super.start();
        } catch (RuntimeException e) {
            addError("Could not start the Cairn appender", e);
        }
    }

    @Override protected void append(ILoggingEvent event) {
        Map<String, Object> attributes = new LinkedHashMap<>(event.getMDCPropertyMap());
        attributes.put("logger", event.getLoggerName());
        attributes.put("thread", event.getThreadName());
        if (event.getKeyValuePairs() != null) {
            for (var kv : event.getKeyValuePairs()) attributes.put(kv.key, kv.value);
        }
        Object trace = attributes.remove("trace_id");
        Map<String, Object> original = null;
        var failure = event.getThrowableProxy();
        if (failure != null) {
            attributes.put("exception", ThrowableProxyUtil.asString(failure));
            original = new LinkedHashMap<>(attributes);
            attributes.putIfAbsent("exception.type", failure.getClassName());
            if (failure.getMessage() != null) {
                attributes.putIfAbsent("exception.message", failure.getMessage());
            }
        }
        var time = Instant.ofEpochMilli(event.getTimeStamp());
        String level = event.getLevel().toString();
        String message = event.getFormattedMessage();
        String traceId = trace == null ? "" : trace.toString();
        try {
            check(client.add(time, level, message, traceId, attributes));
        } catch (Cairn.EventTooLarge tooLarge) {
            // Size checks run before enqueueing. Do not lose a valid stack
            // just because its separate exception message would not fit.
            if (original == null) throw tooLarge;
            check(client.add(time, level, message, traceId, original));
        }
    }

    private void check(String id) {
        if (id.isEmpty()) addError("Cairn queue full, a log was dropped");
    }

    @Override public void stop() {
        super.stop();
        if (client == null) return;
        try {
            client.close();
        } catch (IOException e) {
            addError("Cairn failed to drain the log queue", e);
        }
    }
}
