#!/bin/sh
# Answers each line of prompts.txt with the model, one JSON object to a line.
# Started again after an eviction, it goes on after the last whole answer.
set -u
touch answers.jsonl
llama/llama-server -m model.gguf -ngl 99 -c 4096 -np 1 --no-ui --host s.sock > server.log 2>&1 &
server=$!
trap 'kill $server $loop 2> /dev/null; exit 143' TERM
loop=
n=0
until curl -fs --unix-socket s.sock http://model/health > /dev/null; do
    n=$((n + 1))
    if [ $n -gt 300 ] || ! kill -0 $server 2> /dev/null; then tail -5 server.log >&2; exit 1; fi
    sleep 0.2
done
done=$(grep -c . answers.jsonl)
echo "starting after $done answers"
# In the background, because a shell acts on a signal only between commands.
tail -n +$((done + 1)) prompts.txt | while read -r prompt; do
    curl -fs --unix-socket s.sock http://model/v1/chat/completions \
        -d '{"max_tokens": 200, "messages": [{"role": "user", "content": "'"$prompt"'"}]}' > answer.part || exit 1
    { cat answer.part; echo; } >> answers.jsonl
done &
loop=$!
wait $loop
grep -m1 'Metal\|MTL' server.log
kill $server
[ "$(grep -c . answers.jsonl)" = "$(grep -c . prompts.txt)" ]
