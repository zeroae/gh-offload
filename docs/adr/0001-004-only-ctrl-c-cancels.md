# Only Ctrl-C cancels an offload; any other stop leaves it running

Status: Accepted

Ctrl-C cancels the offload, as it would stop a local command. When the command ends in another way, such as a closed terminal or an agent's time limit, the offload goes on, and `gh offload watch <id>` comes back to it. Agents' time limits are often shorter than these runs, and a cancel can't be undone.

In `gh offload watch`, Ctrl-C stops only the watching. Several people can watch one offload, and looking at somebody else's must not end it. There, `gh offload cancel <id>` cancels.

Ctrl-C reaches the command as an ordinary signal. The command asks GitHub to cancel, says whether GitHub accepted it, and returns 130 without waiting for the machines to stop.

## Considered Options

- **Every stop cancels,** as for a local command. Rejected: an agent's time limit of 10 minutes would throw away a run of 90.
- **Ctrl-C asks first.** Rejected: one more step for the most common wish.
- **Read Ctrl-C as a key, with the terminal in raw mode, and wait until GitHub confirms the cancel.** It worked in a trial with `gh` 2.104.0 on Linux, with a key `d` that leaves the offload running. Dropped before it was built: closing the terminal or `--detach` leaves it running too, Ctrl-C in `watch` cancels nothing, and the machines stop by themselves.
- **Ctrl-C leaves it running, also for the command that started it.** Rejected: people expect it to stop the work, and the runners would go on for nothing.

## Consequences

- A forgotten offload uses the runners until it ends, at most until their limit of 2 hours. The first lines therefore always name the id and the command to come back.
- Nothing may rely on the workstation being there at the end, such as the deletion of the offload branch.
- The signal also ends `gh` at once. So the prompt can be back before the command's last line, and the exit code that the shell sees is the one of `gh`. When only `gh` is killed, the command isn't told at all.
