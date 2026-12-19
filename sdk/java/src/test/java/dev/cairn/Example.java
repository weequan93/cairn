package dev.cairn;

import ch.qos.logback.classic.Logger;
import java.time.Instant;
import java.util.Map;
import org.slf4j.LoggerFactory;
import org.slf4j.MDC;

public final class Example {
    public static void main(String[] args) throws Exception {
        try (var client = new Cairn("sdk-java")) {
            client.log(Instant.now(), "INFO", "java direct", "sdk-check", Map.of("test", true));
        }
        var logger = (Logger) LoggerFactory.getLogger(Example.class);
        logger.setAdditive(false);
        var appender = new CairnAppender();
        appender.setContext(logger.getLoggerContext());
        appender.setService("sdk-java");
        appender.start();
        logger.addAppender(appender);
        MDC.put("trace_id", "sdk-check");
        logger.atWarn().addKeyValue("test", true).log("java logback");
        if (args.length == 1 && "--test-exceptions".equals(args[0])) {
            MDC.put("trace_id", "sdk-errors");
            logger.error("normal", new IllegalStateException("invalid batch size"));
            logger.atError().addKeyValue("exception.message", "approved summary")
                  .addKeyValue("exception.type", "Reported")
                  .setCause(new IllegalStateException("original cause")).log("custom");
            logger.error("masked", new IllegalStateException("no account for operator@example.invalid"));
            logger.error("large", new IllegalStateException("x".repeat(250 * 1024)));
        }
        appender.stop();
        MDC.clear();
    }
}
