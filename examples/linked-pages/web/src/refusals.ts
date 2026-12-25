// Why the wiki refused something, in words for the person who asked. The code
// is what the API promises; the error's own message is for whoever writes code.
import { ApiError } from '@schemas/wiki-api-sdk';

const sentences: Record<string, string> = {
  cycle: 'A page cannot go inside itself, or inside a page that is in it.',
  too_deep: 'That would put pages too many levels deep. Choose a place nearer the top.',
  too_many: 'That is too many pages at once. Try with fewer of them.',
  out_of_reach: 'Some of those pages are not yours to change.',
  parent_deleted: 'The page it would go in is in the trash.',
  not_found: 'That page is gone, or is not for you. Someone may have deleted it or taken it back.',
  forbidden: 'You may read this page, and not do that.',
  link_ended: 'This link has ended. Ask whoever gave it to you for another.',
  sign_in_required: 'This link lets you edit a page. Sign in to use it.',
  unauthorized: 'Sign in to do that.',
};

export function refusal(error: unknown): string {
  const refused = error instanceof ApiError ? error : undefined;
  // Tree's own code, or the API's when it was not Tree that refused.
  const code = refused?.response?.details?.vetoCode ?? refused?.code;
  return sentences[code ?? ''] ?? 'That did not work. Please try again.';
}
