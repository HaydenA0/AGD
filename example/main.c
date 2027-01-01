// Structs, a linked list, a binary tree and a hash map, to try agd with.
//
//   gcc -g -O0 example/main.c -o example/main
//   agd start example

#include <stdio.h>
#include <stdlib.h>
#include <string.h>

// --- Struct ---

struct point {
  int x;
  int y;
};

struct rectangle {
  struct point corner;
  struct point size;
  const char *color;
};

// --- Linked list ---

struct node {
  int value;
  struct node *next;
};

struct node *list_push(struct node *head, int value) {
  struct node *node = malloc(sizeof(struct node));
  node->value = value;
  node->next = head;
  return node;
}

struct node *list_reverse(struct node *head) {
  struct node *previous = NULL;
  while (head != NULL) {
    struct node *next = head->next;
    head->next = previous;
    previous = head;
    head = next;
  }
  return previous;
}

void list_free(struct node *head) {
  while (head != NULL) {
    struct node *next = head->next;
    free(head);
    head = next;
  }
}

// --- Binary search tree ---

struct tree {
  int key;
  struct tree *left;
  struct tree *right;
};

struct tree *tree_insert(struct tree *root, int key) {
  if (root == NULL) {
    struct tree *leaf = malloc(sizeof(struct tree));
    leaf->key = key;
    leaf->left = NULL;
    leaf->right = NULL;
    return leaf;
  }
  if (key < root->key) {
    root->left = tree_insert(root->left, key);
  } else if (key > root->key) {
    root->right = tree_insert(root->right, key);
  }
  return root;
}

void tree_free(struct tree *root) {
  if (root == NULL)
    return;
  tree_free(root->left);
  tree_free(root->right);
  free(root);
}

// --- Hash map, with a linked list in each bucket ---

struct entry {
  char key[12];
  int value;
  struct entry *next;
};

struct hashmap {
  int capacity;
  int count;
  struct entry **buckets;
};

struct hashmap *map_create(int capacity) {
  struct hashmap *map = malloc(sizeof(struct hashmap));
  map->capacity = capacity;
  map->count = 0;
  map->buckets = calloc(capacity, sizeof(struct entry *));
  return map;
}

int map_bucket(struct hashmap *map, const char *key) {
  unsigned hash = 0;
  for (int i = 0; key[i] != '\0'; i++) {
    hash = hash * 31 + (unsigned char)key[i];
  }
  return hash % map->capacity;
}

void map_put(struct hashmap *map, const char *key, int value) {
  int bucket = map_bucket(map, key);
  for (struct entry *e = map->buckets[bucket]; e != NULL; e = e->next) {
    if (strcmp(e->key, key) == 0) {
      e->value = value;
      return;
    }
  }
  struct entry *entry = calloc(1, sizeof(struct entry));
  strncpy(entry->key, key, sizeof(entry->key) - 1);
  entry->value = value;
  entry->next = map->buckets[bucket];
  map->buckets[bucket] = entry;
  map->count++;
}

void map_free(struct hashmap *map) {
  for (int i = 0; i < map->capacity; i++) {
    struct entry *e = map->buckets[i];
    while (e != NULL) {
      struct entry *next = e->next;
      free(e);
      e = next;
    }
  }
  free(map->buckets);
  free(map);
}

int main(void) {
  struct rectangle box = {{1, 2}, {30, 40}, "red"};
  box.corner.x += 10;

  struct node *list = NULL;
  for (long long unsigned int i = 1; i <= 50000; i++) {
    list = list_push(list, i * 10);
  }
  list = list_reverse(list);

  struct tree *tree = NULL;
  int keys[] = {50, 30, 70, 20, 40, 60, 80};
  for (int i = 0; i < 7; i++) {
    tree = tree_insert(tree, keys[i]);
  }

  struct hashmap *ages = map_create(4);
  map_put(ages, "alice", 31);
  map_put(ages, "bob", 25);
  map_put(ages, "carol", 47);
  map_put(ages, "dave", 19);
  map_put(ages, "erin", 52);
  map_put(ages, "bob", 26);

  // A good line for a breakpoint: everything exists here.
  printf("box at %d, list starts with %d, tree with %d, %d ages\n",
         box.corner.x, list->value, tree->key, ages->count);

  list_free(list);
  tree_free(tree);
  map_free(ages);
  return 0;
}
