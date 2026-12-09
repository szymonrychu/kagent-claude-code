#!/bin/sh
# Fake claude: records its args and stdin and replays the canned stream-json in $FAKE_STREAM; with $FAKE_SLEEP it records its pid and hangs.
printf '%s\n' "$*" >> "$FAKE_ARGS"
cat > "$FAKE_ARGS.stdin"
if [ -n "$FAKE_SLEEP" ]; then echo $$ > "$FAKE_ARGS.pid"; exec sleep 60; fi
cat "$FAKE_STREAM"
