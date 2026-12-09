#!/bin/sh
# Fake claude: records its args and stdin and replays the canned stream-json in $FAKE_STREAM.
printf '%s\n' "$*" >> "$FAKE_ARGS"
cat > "$FAKE_ARGS.stdin"
cat "$FAKE_STREAM"
