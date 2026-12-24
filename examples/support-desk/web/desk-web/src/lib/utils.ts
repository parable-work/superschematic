import { clsx, type ClassValue } from 'clsx';
import { twMerge } from 'tailwind-merge';

/** Joins class names, the last of two that set one property winning. shadcn's components import it. */
export function cn(...inputs: ClassValue[]): string {
  return twMerge(clsx(inputs));
}
