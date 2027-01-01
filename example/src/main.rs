fn main() {
    let mut numbers: Vec<u32> = vec![0; 30];

    for number in numbers.iter_mut() {
        *number += 1;
    }

    println!("{numbers:?}");
}
