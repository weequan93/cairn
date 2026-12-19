package dev.cairn;

import ch.qos.logback.classic.Logger;
import java.util.UUID;
import java.util.stream.IntStream;
import org.slf4j.LoggerFactory;
import org.slf4j.MDC;

/** Partner sends a decimal price to a legacy integer importer. */
public final class PriceImport {
    public static void main(String[] args) {
        var logger = (Logger) LoggerFactory.getLogger(PriceImport.class);
        logger.setAdditive(false);
        var appender = new CairnAppender();
        appender.setContext(logger.getLoggerContext());
        appender.setService(args[1]);
        appender.start();
        if (!appender.isStarted()) throw new IllegalStateException("logger did not start");
        logger.addAppender(appender);
        try {
            for (int i = 0; i < 18; i++) {
                MDC.put("trace_id", UUID.randomUUID().toString());
                logger.info("accepted daily price feed");
            }
            MDC.put("trace_id", args[0]);
            MDC.put("contact", args[3]);
            int cents = Integer.parseInt(args[2]);
            throw new AssertionError("Expected a malformed amount, parsed " + cents);
        } catch (NumberFormatException error) {
            // Force a full payload lookup. Only the scorer receives stdout.
            logger.atError().setCause(error)
                  .addKeyValue("rows", IntStream.range(0, 1500).toArray())
                  .log("partner import failed");
            System.out.println("EXPECTED " + error.getMessage());
        } finally {
            appender.stop();
            MDC.clear();
        }
    }
}
