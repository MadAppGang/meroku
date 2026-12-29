import { toast } from "sonner";
import type { ConfigSaveResult } from "../api/infrastructure";
import { NoteCode } from "./ui/status-note";

/** A notice that stays until the person closes it, away from the properties panel. */
const untilClosed = {
	duration: Number.POSITIVE_INFINITY,
	closeButton: true,
	position: "bottom-left",
} as const;

const refusedId = (environment: string) => `save-refused-${environment}`;

/**
 * Says that a save took the comments of removed settings out of the file, with
 * their text and the copy of the file that has them.
 */
export function noticeLostNotes({ backup, lost_comments }: ConfigSaveResult) {
	if (!lost_comments?.length) return;
	toast.warning(
		"Your notes on the removed settings are no longer in the file",
		{
			...untilClosed,
			description: (
				<div className="space-y-2">
					{backup && (
						<p>
							A copy with them is in{" "}
							<NoteCode className="break-all">{backup}</NoteCode>.
						</p>
					)}
					<ul
						aria-label="Removed notes"
						className="max-h-40 list-disc space-y-1 overflow-y-auto pl-4"
					>
						{lost_comments.map((note) => (
							<li
								key={`${note.line} ${note.path} ${note.text}`}
								className="whitespace-pre-line break-words"
							>
								{note.text.replace(/^[ \t]*#+[ \t]?/gm, "")}
							</li>
						))}
					</ul>
				</div>
			),
		},
	);
}

/** Says why a save was refused. The next refusal takes the notice's place. */
export function noticeSaveRefused(environment: string, error: unknown) {
	// fetch reports a server that does not answer as a TypeError.
	const reason =
		error instanceof TypeError
			? "meroku does not answer. Check that it is still running, and make the change again."
			: error instanceof Error
				? error.message
				: String(error);
	toast.error(`Your change to ${environment} was not saved`, {
		...untilClosed,
		id: refusedId(environment),
		description: (
			<p className="max-h-40 overflow-y-auto whitespace-pre-line break-words">
				{reason}
			</p>
		),
	});
}

/** Closes the notice of a refused save: a later save has stored the change too. */
export function clearSaveRefused(environment: string) {
	toast.dismiss(refusedId(environment));
}
