# One piece fails with its own code while the other still runs.
if [ "$1" = bad ]; then echo "about to fail"; exit 7; fi
for i in $(seq ${TICKS:-6}); do echo "tick $i"; sleep 5; done
