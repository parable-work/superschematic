// Who may use the wiki. A bearer token names a person, which is for a demo
// alone: a real app puts its own sign-in here.
export interface Person {
  readonly id: string;
  readonly name: string;
  readonly token: string;
}

export const people: readonly Person[] = [
  { id: '11111111-1111-4111-8111-111111111111', name: 'Ann', token: 'ann-token' },
  { id: '22222222-2222-4222-8222-222222222222', name: 'Bob', token: 'bob-token' },
];
