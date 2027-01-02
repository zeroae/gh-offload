# A snapshot sends only the files as they are now, checked first

Status: Proposed

The commit of a snapshot has the newest ancestor of HEAD that GitHub already has as its parent, not HEAD itself. So commits that were never pushed stay on the workstation, and what an offload sends is the difference between two trees. The command checks that difference before it pushes, and refuses when a new or changed file looks like a secret, by its name or its content, or is larger than 10 MB. It never asks, because agents run it with nobody to answer; `--allow <path>` lets one file through these checks. A snapshot with Git LFS files is refused, and no flag changes that.

The check is there because nothing else does it. Push protection is off in the private repos, the push skips the user's own hooks, and a pushed commit can stay readable after its branch is deleted.

## Considered Options

- **HEAD as the parent, with only the files checked.** Rejected: a secret that was committed and later removed goes out unnoticed. The first prototype did this.
- **HEAD as the parent, with every unpushed commit checked.** Rejected: the offload then refuses for a file that is no longer there, and only rewriting history helps.
- **Leave a suspect file out and go on.** Rejected: the run then fails on a missing file, far from the cause.
- **Upload new LFS content with the snapshot.** Rejected by the owner: GitHub keeps LFS content for good, and only support, or deleting the repo, removes it.
- **Let LFS files through when GitHub already has their content.** It worked in a trial ([issue 14](https://github.com/zeroae/gh-offload/issues/14)): the runner needs git-lfs installed first, and the command has to ask GitHub's LFS server about each file. Dropped before it was built, since no private repo checked on 2027-01-01 uses LFS.
- **Check file names only.** Rejected: a key pasted into a source file goes through.

## Consequences

- On the runner, `git log` doesn't show the user's unpushed commits. The files are the same.
- The command carries a secret scanner. Betterleaks is the choice: it is written in Go, can be used as a library, and its author names it as the successor of Gitleaks. It can also test a found key against the service it belongs to; that stays off, since it would send the key out.
- A line with a `betterleaks:allow` comment passes. A file that can't hold a comment needs `--allow` each time it is new or changed.
- This is a guard against accidents and not a security boundary: whoever runs the command can also pass `--allow`.
- A repo that uses LFS can't offload. Without the refusal, the command would run against pointer files and could report a wrong result.
- A file that the repo's attributes give to LFS counts as an LFS file, also when it isn't a pointer in the snapshot. That happens on a workstation without git-lfs.
