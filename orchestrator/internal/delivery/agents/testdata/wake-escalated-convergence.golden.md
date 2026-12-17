## not-converging

Escalation: not converging. Actions: retry, accept, amend, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. If you start a Run to re-check this escalation, wait_for it with escalation: true: dude does not hand the escalation to the person while it runs, and gives you 15 minutes after it ends to decide. Findings: fnd_1, fnd_2. Their criteria remain unmet after consecutive fixes, or fixes keep causing new blockers. Another fixer needs your direction: retry says how to fix differently. Accept needs the person's risk acceptance, and amend needs the person's intended behaviour replacing the named criteria, as a noted choice or their own words.

## stuck

Escalation: stuck. Actions: retry, accept, stop. Decide non-person-only actions directly with decide_escalation and your note; explicit retries may extend rounds. Person-only actions need ask_person: one question, exactly one recommended choice, proposed reason where required; the owner's pick decides directly. If you start a Run to re-check this escalation, wait_for it with escalation: true: dude does not hand the escalation to the person while it runs, and gives you 15 minutes after it ends to decide. Retry needs your direction for the next fix in its note. Findings: fnd_3.

