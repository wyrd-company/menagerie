import { useEffect, useRef, useState } from "react";
import { getJob } from "../api/client.ts";
import { terminalStates, type Job } from "../api/types.ts";

const interval = 3_000;

/**
 * Reads a job's summary again every few seconds while it is active and runs.
 * A move's hosts and what it waits for are in the summary alone: no event
 * of the job's stream carries them.
 */
export function useJobSummary(jobId: string, active: boolean): Job | null {
  const [job, setJob] = useState<Job | null>(null);
  const done = job !== null && terminalStates.has(job.state);

  useEffect(() => {
    if (!active || done) return;
    let current = true;
    let reading = false;
    const read = () => {
      if (reading || document.visibilityState !== "visible") return;
      reading = true;
      getJob(jobId)
        .then(
          (next) => {
            if (current) setJob(next);
          },
          // The last summary stays until a read succeeds.
          () => undefined,
        )
        .finally(() => {
          reading = false;
        });
    };
    read();
    const timer = window.setInterval(read, interval);
    document.addEventListener("visibilitychange", read);
    return () => {
      current = false;
      window.clearInterval(timer);
      document.removeEventListener("visibilitychange", read);
    };
  }, [jobId, active, done]);

  return job;
}

/**
 * A move goes on after the service restarts, with a new history whose event
 * ids begin again. A summary that counts fewer events than an earlier one did
 * says so, and the stream is then read from its start.
 */
export function useRestartOnNewHistory(job: Job | null, restart: () => void) {
  const seen = useRef(0);
  useEffect(() => {
    if (!job) return;
    if (job.lastEventId < seen.current) restart();
    seen.current = job.lastEventId;
  }, [job, restart]);
}
